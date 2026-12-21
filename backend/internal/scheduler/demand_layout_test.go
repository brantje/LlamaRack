package scheduler

import (
	"testing"

	"github.com/brantje/llamarack/backend/internal/ggufmeta"
	"github.com/brantje/llamarack/backend/internal/hardware"
)

const testMiB = int64(1024 * 1024)

// testLayout has two recurrent blocks, one full-attention block and one
// sliding-window block. Every block has 1000 MiB of routed experts.
func testLayout() *ggufmeta.Layout {
	block := func(kv, swa, recurrent bool, keyWidth, valueWidth int64) ggufmeta.BlockLayout {
		return ggufmeta.BlockLayout{
			ExpertBytes: 1000 * testMiB, DenseBytes: 100 * testMiB,
			KV: kv, SlidingWindow: swa, Recurrent: recurrent, KeyWidth: keyWidth, ValueWidth: valueWidth,
		}
	}
	return &ggufmeta.Layout{
		TensorBytes: 6500 * testMiB, InputBytes: 2000 * testMiB, OutputBytes: 100 * testMiB,
		Blocks: []ggufmeta.BlockLayout{
			block(false, false, true, 0, 0),
			block(false, false, true, 0, 0),
			block(true, false, false, 512, 512),
			block(true, true, false, 256, 0),
		},
		SlidingWindow: 1024, RecurrentStateBytes: 2 * testMiB, Shards: 1,
	}
}

func layoutDemand(options map[string]string) ResourceDemand {
	return EstimateDemand(DemandInput{
		WeightsBytes: 6500 * testMiB, Context: 8192,
		Metadata: KVMetadata{BlockCount: 4, ExpertCount: 8, Embedding: 1024, HeadCount: 8, KVHeadCount: 2, Layout: testLayout()},
		Options:  options,
	})
}

func sumLayerBytes(units []LayerDemand) int64 {
	total := int64(0)
	for _, unit := range units {
		total += unit.Bytes
	}
	return total
}

func TestEstimateLayoutDemandFullOffload(t *testing.T) {
	demand := layoutDemand(nil)
	// Full attention: 8192 cells * (512+512)*2 bytes. Sliding window: (1024*4
	// slots + 512 ubatch) cells * 256*2*2 bytes (no V projection counts K twice).
	// Recurrent: 2 MiB per slot, 4 llama-server auto slots.
	fullKV, swaKV, recurrent := int64(8192*2048), int64(4608*1024), 8*testMiB
	if want := fullKV + swaKV + 2*recurrent; demand.KVCacheBytes != want {
		t.Fatalf("cache=%d want %d", demand.KVCacheBytes, want)
	}
	if len(demand.GPULayers) != 5 || demand.GPULayers[4].Bytes != 100*testMiB {
		t.Fatalf("expected four blocks and the output layer last: %+v", demand.GPULayers)
	}
	if demand.GPULayers[0].Bytes != 1100*testMiB+recurrent || demand.GPULayers[2].Bytes != 1100*testMiB+fullKV {
		t.Fatalf("layer bytes must include their cache: %+v", demand.GPULayers)
	}
	// 5% of the offloaded weights is 225 MiB, below the 256 MiB floor.
	wantOverhead := minRuntimeOverheadMiB
	if layerOverhead := 4*(1100*testMiB/20) + 100*testMiB/20; demand.GPULayers[0].OverheadBytes != 1100*testMiB/20 || layerOverhead >= wantOverhead {
		t.Fatalf("per-layer overhead=%d", demand.GPULayers[0].OverheadBytes)
	}
	if demand.RuntimeOverheadBytes != wantOverhead {
		t.Fatalf("overhead=%d want %d", demand.RuntimeOverheadBytes, wantOverhead)
	}
	if demand.HostRAMBytes != 2000*testMiB || demand.HostResidentBytes != 2000*testMiB {
		t.Fatalf("input embeddings stay in host RAM: host=%d resident=%d", demand.HostRAMBytes, demand.HostResidentBytes)
	}
	vram := 4500*testMiB + demand.KVCacheBytes + wantOverhead
	if demand.VRAMBytes() != vram || demand.GPUSplittableBytes != vram || demand.GPUFixedBytes != 0 {
		t.Fatalf("vram=%d splittable=%d fixed=%d want %d", demand.VRAMBytes(), demand.GPUSplittableBytes, demand.GPUFixedBytes, vram)
	}
	if demand.WeightsBytes != 6500*testMiB || demand.Confidence != "high" {
		t.Fatalf("weights=%d confidence=%s", demand.WeightsBytes, demand.Confidence)
	}
}

func TestEstimateLayoutDemandExpertOffload(t *testing.T) {
	full := layoutDemand(nil)
	partial := layoutDemand(map[string]string{"n-cpu-moe": "2"})
	if partial.HostRAMBytes != 4000*testMiB {
		t.Fatalf("experts of the first two blocks move to host RAM: %d", partial.HostRAMBytes)
	}
	if partial.GPULayers[0].Bytes != full.GPULayers[0].Bytes-1000*testMiB || partial.GPULayers[2].Bytes != full.GPULayers[2].Bytes {
		t.Fatalf("only the first blocks lose their experts: %+v", partial.GPULayers)
	}
	all := layoutDemand(map[string]string{"cpu-moe": "true"})
	if all.HostRAMBytes != 6000*testMiB || len(all.GPULayers) != 5 {
		t.Fatalf("cpu-moe keeps every block's experts in host RAM: host=%d layers=%d", all.HostRAMBytes, len(all.GPULayers))
	}
	if all.VRAMBytes() >= partial.VRAMBytes() {
		t.Fatalf("more expert offload must need less VRAM: %d >= %d", all.VRAMBytes(), partial.VRAMBytes())
	}
}

func TestEstimateLayoutDemandGPULayers(t *testing.T) {
	full := layoutDemand(nil)
	for _, raw := range []string{"auto", "all", "-1", "garbage", "99"} {
		if got := layoutDemand(map[string]string{"n-gpu-layers": raw}); len(got.GPULayers) != 5 {
			t.Fatalf("n-gpu-layers=%s offloaded %d layers", raw, len(got.GPULayers))
		}
	}
	// llama.cpp offloads the last -ngl layers with the output layer counted last,
	// so -ngl equal to the block count keeps block 0 on the CPU.
	blocks := layoutDemand(map[string]string{"n-gpu-layers": "4"})
	if len(blocks.GPULayers) != 4 || blocks.GPULayers[3].Bytes != 100*testMiB {
		t.Fatalf("-ngl 4 layers=%+v", blocks.GPULayers)
	}
	if want := 2000*testMiB + 1100*testMiB + 8*testMiB; blocks.HostRAMBytes != want {
		t.Fatalf("-ngl 4 host=%d want %d", blocks.HostRAMBytes, want)
	}
	outputOnly := layoutDemand(map[string]string{"gpu-layers": "1"})
	if len(outputOnly.GPULayers) != 1 || outputOnly.GPULayers[0].Bytes != 100*testMiB {
		t.Fatalf("-ngl 1 must offload only the output layer: %+v", outputOnly.GPULayers)
	}
	cpu := EstimateDemand(DemandInput{
		WeightsBytes: 6500 * testMiB, CompanionBytes: 50 * testMiB, Context: 8192,
		Metadata: KVMetadata{BlockCount: 4, Embedding: 1024, HeadCount: 8, Layout: testLayout()},
		Options:  map[string]string{"n-gpu-layers": "0"},
	})
	wantOverhead := 6500 * testMiB / 20
	if cpu.VRAMBytes() != 0 || cpu.GPULayers != nil || cpu.RuntimeOverheadBytes != wantOverhead {
		t.Fatalf("cpu-only demand=%+v", cpu)
	}
	if want := 6500*testMiB + full.KVCacheBytes + 50*testMiB + wantOverhead; cpu.HostRAMBytes != want {
		t.Fatalf("cpu-only host=%d want %d", cpu.HostRAMBytes, want)
	}
}

func TestEstimateLayoutDemandCacheOptions(t *testing.T) {
	full := layoutDemand(nil)
	moved := layoutDemand(map[string]string{"no-kv-offload": "true"})
	if moved.HostRAMBytes != 2000*testMiB+full.KVCacheBytes || sumLayerBytes(moved.GPULayers) != 4500*testMiB {
		t.Fatalf("no-kv-offload must move every cache to host RAM: %+v", moved)
	}
	single := layoutDemand(map[string]string{"parallel": "1", "ubatch-size": "256"})
	if want := int64(8192*2048) + (1024+256)*1024 + 2*2*testMiB; single.KVCacheBytes != want {
		t.Fatalf("one slot cache=%d want %d", single.KVCacheBytes, want)
	}
	swaFull := layoutDemand(map[string]string{"swa-full": "true", "parallel": "1"})
	if want := int64(8192*2048) + 8192*1024 + 2*2*testMiB; swaFull.KVCacheBytes != want {
		t.Fatalf("swa-full cache=%d want %d", swaFull.KVCacheBytes, want)
	}
	quantized := layoutDemand(map[string]string{"cache-type-k": "q8_0", "cache-type-v": "q8_0", "parallel": "1"})
	if want := int64(8192*1024) + (1024+512)*512 + 2*2*testMiB; quantized.KVCacheBytes != want {
		t.Fatalf("q8_0 cache=%d want %d", quantized.KVCacheBytes, want)
	}

	layout := testLayout()
	layout.IndexerKeyLength = 128
	layout.Blocks[2].KeyWidth = 0
	indexed := EstimateDemand(DemandInput{
		WeightsBytes: 6500 * testMiB, Context: 8192,
		Metadata: KVMetadata{BlockCount: 4, Embedding: 1024, HeadCount: 8, KVHeadCount: 2, Layout: layout},
		Options:  map[string]string{"parallel": "1"},
	})
	// Block 2 falls back to metadata: 2 KV heads * 128 dims * 2 (K+V) * 2 bytes.
	metadataKV := int64(8192 * 2 * 128 * 2 * 2)
	indexer := int64(8192+1536) * 128 * 2
	if want := metadataKV + 1536*1024 + indexer + 2*2*testMiB; indexed.KVCacheBytes != want {
		t.Fatalf("indexer cache=%d want %d", indexed.KVCacheBytes, want)
	}
}

func TestEstimateLayoutDemandCompanionAndOverheadFloor(t *testing.T) {
	demand := EstimateDemand(DemandInput{
		WeightsBytes: 6500 * testMiB, CompanionBytes: 300 * testMiB, Context: 8192,
		Metadata: KVMetadata{BlockCount: 4, Embedding: 1024, HeadCount: 8, Layout: testLayout()},
	})
	if demand.GPUFixedBytes != 300*testMiB || demand.WeightsBytes != 6800*testMiB {
		t.Fatalf("companion demand=%+v", demand)
	}
	tiny := &ggufmeta.Layout{TensorBytes: 10 * testMiB, Blocks: []ggufmeta.BlockLayout{{DenseBytes: 10 * testMiB}}}
	small := EstimateDemand(DemandInput{CompanionBytes: -1, Metadata: KVMetadata{BlockCount: 1, Layout: tiny}})
	if small.RuntimeOverheadBytes != minRuntimeOverheadMiB || small.WeightsBytes != 10*testMiB || small.VRAMBytes() != 10*testMiB+minRuntimeOverheadMiB {
		t.Fatalf("small model overhead floor=%+v", small)
	}
	cpu := EstimateDemand(DemandInput{Metadata: KVMetadata{BlockCount: 1, Layout: tiny}, Options: map[string]string{"n-gpu-layers": "0"}})
	if cpu.RuntimeOverheadBytes != minRuntimeOverheadMiB {
		t.Fatalf("cpu-only overhead floor=%d", cpu.RuntimeOverheadBytes)
	}
}

func TestDemandLayoutFallsBackToFileSize(t *testing.T) {
	layout := testLayout()
	base := DemandInput{Context: 8192, Metadata: KVMetadata{BlockCount: 4, Embedding: 1024, HeadCount: 8, Layout: layout}}
	for name, input := range map[string]DemandInput{
		"no layout":     {WeightsBytes: 6500 * testMiB, Metadata: KVMetadata{BlockCount: 4}},
		"no blocks":     {WeightsBytes: 6500 * testMiB, Metadata: KVMetadata{Layout: &ggufmeta.Layout{TensorBytes: 1}}},
		"no tensors":    {WeightsBytes: 6500 * testMiB, Metadata: KVMetadata{Layout: &ggufmeta.Layout{Blocks: make([]ggufmeta.BlockLayout, 1)}}},
		"stale larger":  {WeightsBytes: 7000 * testMiB, Metadata: base.Metadata},
		"stale smaller": {WeightsBytes: 6000 * testMiB, Metadata: base.Metadata},
	} {
		if demandLayout(input) != nil {
			t.Fatalf("%s: layout must be ignored", name)
		}
	}
	if demand := EstimateDemand(DemandInput{WeightsBytes: 7000 * testMiB, Metadata: base.Metadata}); demand.GPULayers != nil || demand.HostResidentBytes != 0 {
		t.Fatalf("a stale layout must use the file-size estimate: %+v", demand)
	}
	for _, weights := range []int64{0, 6500*testMiB + 300*testMiB, 6500*testMiB - 60*testMiB} {
		base.WeightsBytes = weights
		if demandLayout(base) != layout {
			t.Fatalf("weights=%d must use the layout", weights)
		}
	}
	tiny := DemandInput{WeightsBytes: 100 * testMiB, Metadata: KVMetadata{Layout: &ggufmeta.Layout{TensorBytes: 150 * testMiB, Blocks: make([]ggufmeta.BlockLayout, 1)}}}
	if demandLayout(tiny) == nil {
		t.Fatal("small models get a minimum slack")
	}
}

func TestAttentionLayerCountForHybridMetadata(t *testing.T) {
	hybrid := KVMetadata{BlockCount: 41, Embedding: 2048, HeadCount: 16, KVHeadCount: 2, KeyLength: 256, ValueLength: 256, FullAttentionInterval: 4, NextNLayers: 1}
	if got := attentionLayerCount(hybrid); got != 11 {
		t.Fatalf("hybrid attention layers=%d want 11", got)
	}
	demand := EstimateDemand(DemandInput{WeightsBytes: testMiB, Context: 1000, Metadata: hybrid})
	if want := int64(1000 * 11 * 2 * (256*2 + 256*2)); demand.KVCacheBytes != want {
		t.Fatalf("hybrid KV=%d want %d", demand.KVCacheBytes, want)
	}
	for _, invalid := range []KVMetadata{
		{BlockCount: 8},
		{BlockCount: 8, FullAttentionInterval: 4, NextNLayers: -1},
		{BlockCount: 8, FullAttentionInterval: 4, NextNLayers: 9},
	} {
		if got := attentionLayerCount(invalid); got != 8 {
			t.Fatalf("%+v attention layers=%d want all blocks", invalid, got)
		}
	}
}

func TestLayoutMatchesWeights(t *testing.T) {
	layout := &ggufmeta.Layout{TensorBytes: 10 * 1024 * testMiB, Blocks: []ggufmeta.BlockLayout{{DenseBytes: 1}}}
	for name, tc := range map[string]struct {
		layout  *ggufmeta.Layout
		weights int64
		want    bool
	}{
		"nil layout":          {nil, 1, false},
		"no blocks":           {&ggufmeta.Layout{TensorBytes: 1}, 1, false},
		"no tensor bytes":     {&ggufmeta.Layout{Blocks: []ggufmeta.BlockLayout{{}}}, 1, false},
		"unknown weights":     {layout, 0, true},
		"within 5%":           {layout, 10*1024*testMiB + 500*testMiB, true},
		"beyond 5%":           {layout, 10*1024*testMiB + 600*testMiB, false},
		"within 64 MiB slack": {&ggufmeta.Layout{TensorBytes: 100 * testMiB, Blocks: layout.Blocks}, 160 * testMiB, true},
	} {
		if got := LayoutMatchesWeights(tc.layout, tc.weights); got != tc.want {
			t.Errorf("%s: got %v want %v", name, got, tc.want)
		}
	}
}

// TestEstimateLayoutDemandRowSplitUsesPooledVRAM: with split-mode=row llama.cpp
// splits every weight matrix across the GPUs, so a layer larger than one GPU
// still runs. Whole-layer demand must not be produced for row splits.
func TestEstimateLayoutDemandRowSplitUsesPooledVRAM(t *testing.T) {
	layer := layoutDemand(nil)
	row := layoutDemand(map[string]string{"--split-mode": " ROW "})
	if len(row.GPULayers) != 0 || len(layer.GPULayers) == 0 {
		t.Fatalf("row split must not produce layer demand: row=%d layer=%d", len(row.GPULayers), len(layer.GPULayers))
	}
	if row.VRAMBytes() != layer.VRAMBytes() || row.KVCacheBytes != layer.KVCacheBytes {
		t.Fatalf("row split changes placement, not totals: row=%+v layer=%+v", row, layer)
	}
	if want := row.KVCacheBytes + row.RuntimeOverheadBytes; row.GPUFixedBytes != want {
		t.Fatalf("row split keeps KV and overhead on the main GPU: fixed=%d want %d", row.GPUFixedBytes, want)
	}

	// Two GPUs with 1500 MiB usable each and a 1800 MiB layer: a layer split
	// cannot place it, a row split fits pooled VRAM.
	big := &ggufmeta.Layout{TensorBytes: 2200 * testMiB, Blocks: []ggufmeta.BlockLayout{{DenseBytes: 1800 * testMiB}, {DenseBytes: 400 * testMiB}}}
	demand := func(options map[string]string) ResourceDemand {
		return EstimateDemand(DemandInput{WeightsBytes: 2200 * testMiB, Metadata: KVMetadata{BlockCount: 2, Layout: big}, Options: options})
	}
	snapshot := hardware.Snapshot{GPUs: []hardware.GPU{gpuWithUsable("CUDA0", 1500), gpuWithUsable("CUDA1", 1500)}}
	layerPlacement, err := PlanPlacement(snapshot, DemandPlacementRequest(PlacementRequest{}, demand(nil)))
	if err != nil || layerPlacement.Fits {
		t.Fatalf("a layer split cannot place an 1800 MiB layer on 1500 MiB GPUs: %+v err=%v", layerPlacement, err)
	}
	rowPlacement, err := PlanPlacement(snapshot, DemandPlacementRequest(PlacementRequest{}, demand(map[string]string{"split-mode": "row"})))
	if err != nil || !rowPlacement.Fits || len(rowPlacement.Devices) != 2 {
		t.Fatalf("a row split fits pooled VRAM: %+v err=%v", rowPlacement, err)
	}
}
