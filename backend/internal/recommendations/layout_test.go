package recommendations

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/brantje/llamarack/backend/internal/ggufmeta"
	"github.com/brantje/llamarack/backend/internal/hardware"
	"github.com/brantje/llamarack/backend/internal/models"
	"github.com/brantje/llamarack/backend/internal/scheduler"
)

const (
	qwen4ExpWeights = int64(54142177760) // logical size of both real shards
	layoutMiB       = int64(1024 * 1024)
)

// extractQwen4ExpFixture writes the header-only Qwen4-35B-A3B Q6_K layout
// fixture (real tensor directory, no payload) and returns its first shard.
func extractQwen4ExpFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for index := 1; index <= 2; index++ {
		name := "qwen4exp-35b-a3b-q6k-0000" + strconv.Itoa(index) + "-of-00002.gguf"
		compressed, err := os.Open(filepath.Join("..", "ggufmeta", "testdata", name+".gz"))
		if err != nil {
			t.Fatal(err)
		}
		reader, err := gzip.NewReader(compressed)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		compressed.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "qwen4exp-35b-a3b-q6k-00001-of-00002.gguf")
}

// dualRTX4060Ti is an idle pair of 16 GiB cards with ~300 MiB of driver usage.
func dualRTX4060Ti() hardware.Snapshot {
	total := 16380 * layoutMiB
	return hardware.Snapshot{
		RAMTotalBytes: 125 * 1024 * layoutMiB, RAMAvailableBytes: 79 * 1024 * layoutMiB,
		GPUs: []hardware.GPU{
			{ID: "CUDA0", TotalBytes: total, FreeBytes: total - 300*layoutMiB},
			{ID: "CUDA1", TotalBytes: total, FreeBytes: total - 300*layoutMiB},
		},
	}
}

func moeCapabilities() Capabilities {
	return Capabilities{NCPUMoe: true, CPUMoe: true, NoKVOffload: true, GPULayers: true, GPULayersOption: "n-gpu-layers"}
}

func qwen4ExpInstanceOptions() map[string]string {
	return map[string]string{"ctx-size": "256000", "load-mode": "none", "spec-type": "draft-mtp", "spec-draft-n-max": "16", "spec-draft-p-min": "0.8"}
}

func withinShare(got, want int64, share float64) bool {
	return math.Abs(float64(got-want)) <= float64(want)*share
}

// TestQwen4ExpPlacementKeepsMostExpertsOnGPU is the regression for a
// Qwen4-35B-A3B Q6_K instance at 256k context on two 16 GiB GPUs. The file-size
// estimate counted the 20 GiB per-layer embedding table and a full-attention KV
// cache for all 41 blocks as VRAM, so the planner kept every routed expert in
// host RAM (--cpu-moe) and generation fell below 1 token/s.
func TestQwen4ExpPlacementKeepsMostExpertsOnGPU(t *testing.T) {
	metadata, err := ReadMetadata(extractQwen4ExpFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Layout == nil || metadata.LayoutWarning != "" || metadata.FullAttentionInterval != 4 || metadata.NextNLayers != 1 {
		t.Fatalf("metadata=%+v", metadata)
	}
	snapshot := dualRTX4060Ti()
	runtime := RuntimeConfig{GPUMode: "auto", Options: qwen4ExpInstanceOptions()}
	request := runtimeRequest(snapshot, nil, qwen4ExpWeights, 0, 256000, metadata, nil, moeCapabilities(), runtime)
	plan, err := scheduler.PlanRuntime(request)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Fits || plan.Mode != "moe" || plan.Options["cpu-moe"] != "" {
		t.Fatalf("expected partial expert offload, got mode=%s options=%v", plan.Mode, plan.Options)
	}
	if blocks, err := strconv.Atoi(plan.Options["n-cpu-moe"]); err != nil || blocks < 6 || blocks > 12 {
		t.Fatalf("n-cpu-moe=%q, want 6..12 of 41 blocks", plan.Options["n-cpu-moe"])
	}
	if len(plan.Placement.Devices) != 2 || len(plan.Placement.DeviceDemand) != 2 {
		t.Fatalf("placement=%+v", plan.Placement)
	}
	for _, device := range plan.Placement.DeviceDemand {
		if device.Bytes > snapshot.GPUs[0].FreeBytes-1024*layoutMiB {
			t.Fatalf("device %s demand %d exceeds usable VRAM", device.DeviceID, device.Bytes)
		}
	}

	// Without the tensor layout, the hybrid-attention metadata still avoids the
	// all-blocks KV estimate, but expert sizing falls back to file size.
	metadataOnly := metadata
	metadataOnly.Layout = nil
	fallback, err := scheduler.PlanRuntime(runtimeRequest(snapshot, nil, qwen4ExpWeights, 0, 256000, metadataOnly, nil, moeCapabilities(), runtime))
	if err != nil {
		t.Fatal(err)
	}
	fallbackBlocks, _ := strconv.Atoi(fallback.Options["n-cpu-moe"])
	planned, _ := strconv.Atoi(plan.Options["n-cpu-moe"])
	if !fallback.Fits || fallback.Options["cpu-moe"] != "" || fallbackBlocks <= planned {
		t.Fatalf("metadata fallback=%v", fallback.Options)
	}
	// The original estimate: file size and a KV cache for every block.
	fileSize := metadataOnly
	fileSize.FullAttentionInterval, fileSize.NextNLayers = 0, 0
	legacy, err := scheduler.PlanRuntime(runtimeRequest(snapshot, nil, qwen4ExpWeights, 0, 256000, fileSize, nil, moeCapabilities(), runtime))
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Options["cpu-moe"] != "true" {
		t.Fatalf("the file-size estimate is expected to spill every expert: %v", legacy.Options)
	}
}

// TestQwen4ExpEstimateMatchesLlamaCppFit compares the layout estimate with the
// memory llama.cpp's fit-params printed for the same GGUF at -c 256000 -np 1:
// GPU model 29482 MiB, host model 21267 MiB, context 6312 MiB, compute 1462 MiB.
func TestQwen4ExpEstimateMatchesLlamaCppFit(t *testing.T) {
	metadata, err := ReadMetadata(extractQwen4ExpFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	memory := runtimeMemory(qwen4ExpWeights, 0, 256000, metadata, map[string]string{"parallel": "1"})
	for name, check := range map[string][2]int64{
		"host-resident weights": {memory.HostResidentBytes, 21267 * layoutMiB},
		"KV cache":              {memory.KVCacheBytes, 6312 * layoutMiB},
		"full-offload VRAM":     {memory.FullOffloadVRAMBytes, (29482 + 6312 + 1462) * layoutMiB},
	} {
		if !withinShare(check[0], check[1], 0.10) {
			t.Fatalf("%s=%d MiB, llama.cpp reported %d MiB", name, check[0]/layoutMiB, check[1]/layoutMiB)
		}
	}
	if memory.CPUOnlyRAMBytes <= memory.FullOffloadVRAMBytes {
		t.Fatalf("CPU-only RAM must include the host-resident embeddings: %+v", memory)
	}
}

func TestAnalyzeRuntimeUsesTensorLayout(t *testing.T) {
	path := extractQwen4ExpFixture(t)
	model := models.Model{ID: "qwen4", TotalBytes: qwen4ExpWeights, ContextLength: 256000, Quantization: "Q6_K"}
	runtime := RuntimeConfig{GPUMode: "auto", Options: qwen4ExpInstanceOptions()}
	result := AnalyzeRuntime(model, path, dualRTX4060Ti(), 131072, nil, moeCapabilities(), runtime)
	if result.Confidence != "high" || result.MetadataWarning != "" {
		t.Fatalf("an MoE estimate from the tensor layout is high confidence: %+v", result)
	}
	if result.Memory.HostResidentBytes/layoutMiB != 21267 || result.Memory.FullOffloadVRAMBytes >= qwen4ExpWeights {
		t.Fatalf("memory=%+v", result.Memory)
	}
	if !result.CurrentFit || result.Offload.Mode != "moe" || result.Offload.NCPUMoe <= 0 || result.Offload.NCPUMoe >= 41 {
		t.Fatalf("offload=%+v", result.Offload)
	}
	if !strings.Contains(result.Offload.Reason, "GGUF tensor layout") {
		t.Fatalf("reason=%q", result.Offload.Reason)
	}
	legacy := AnalyzeWithCapabilities(model, path, dualRTX4060Ti(), 131072, nil, moeCapabilities())
	if legacy.Confidence != "high" || legacy.Memory.HostResidentBytes/layoutMiB != 21267 {
		t.Fatalf("legacy analysis=%+v", legacy)
	}
}

func TestReadMetadataReportsUnreadableTensorLayout(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, tensors uint64, tail []byte) string {
		var b bytes.Buffer
		b.WriteString("GGUF")
		for _, value := range []any{uint32(3), tensors, uint64(2)} {
			_ = binary.Write(&b, binary.LittleEndian, value)
		}
		for _, kv := range []struct {
			key, value string
		}{{"general.architecture", "llama"}} {
			_ = binary.Write(&b, binary.LittleEndian, uint64(len(kv.key)))
			b.WriteString(kv.key)
			_ = binary.Write(&b, binary.LittleEndian, uint32(8))
			_ = binary.Write(&b, binary.LittleEndian, uint64(len(kv.value)))
			b.WriteString(kv.value)
		}
		key := "llama.block_count"
		_ = binary.Write(&b, binary.LittleEndian, uint64(len(key)))
		b.WriteString(key)
		_ = binary.Write(&b, binary.LittleEndian, uint32(4))
		_ = binary.Write(&b, binary.LittleEndian, uint32(2))
		b.Write(tail)
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	broken, err := ReadMetadata(write("broken.gguf", 3, nil))
	if err != nil {
		t.Fatal(err)
	}
	if broken.Layout != nil || !strings.Contains(broken.LayoutWarning, "fall back to GGUF file size") {
		t.Fatalf("broken tensor directory=%+v", broken)
	}
	if got := metadataWarning(broken, nil); got != broken.LayoutWarning {
		t.Fatalf("warning=%q", got)
	}
	if got := metadataWarning(broken, errors.New("metadata failed")); got != "metadata failed" {
		t.Fatalf("a metadata error takes precedence: %q", got)
	}
	empty, err := ReadMetadata(write("empty.gguf", 0, nil))
	if err != nil || empty.Layout != nil || empty.LayoutWarning != "" {
		t.Fatalf("a GGUF without tensors has no layout warning: %+v err=%v", empty, err)
	}
}

func TestSchedulerMetadataAndConfidence(t *testing.T) {
	layout := &ggufmeta.Layout{TensorBytes: 1}
	metadata := Metadata{
		Architecture: "a", ContextLength: 1, BlockCount: 2, Embedding: 3, HeadCount: 4, KVHeadCount: 5,
		KeyLength: 6, ValueLength: 7, ExpertCount: 8, ExpertUsedCount: 9, FullAttentionInterval: 10, NextNLayers: 11, Layout: layout,
	}
	want := scheduler.KVMetadata{
		Architecture: "a", ContextLength: 1, BlockCount: 2, Embedding: 3, HeadCount: 4, KVHeadCount: 5,
		KeyLength: 6, ValueLength: 7, ExpertCount: 8, ExpertUsedCount: 9, FullAttentionInterval: 10, NextNLayers: 11, Layout: layout,
	}
	if got := metadata.SchedulerMetadata(); got != want {
		t.Fatalf("scheduler metadata=%+v", got)
	}
	if got := capConfidence("high", Metadata{ExpertCount: 8}); got != "medium" {
		t.Fatalf("MoE without layout=%s", got)
	}
	if got := capConfidence("high", Metadata{ExpertCount: 8, Layout: layout}); got != "high" {
		t.Fatalf("MoE with layout=%s", got)
	}
	if got := capConfidence("high", Metadata{}); got != "high" {
		t.Fatalf("dense=%s", got)
	}
	if got := capConfidence("low", Metadata{ExpertCount: 8}); got != "low" {
		t.Fatalf("low stays low: %s", got)
	}
}

func TestGenerationSpeedReadsOnlyActiveExperts(t *testing.T) {
	gib := int64(1024 * 1024 * 1024)
	snapshot := hardware.Snapshot{
		RAMBandwidthBytesPerSecond: 52_000_000_000,
		GPUs:                       []hardware.GPU{{ID: "CUDA0", MemoryBandwidthBytesPerSecond: 288_000_000_000, PCIeBandwidthBytesPerSecond: 15_753_846_153}},
	}
	memory := MemoryEstimate{WeightsBytes: 20 * gib, KVCacheBytes: gib}
	guide := ClassifyQuantization("Q4_K_M")
	dense := Metadata{BlockCount: 40, Embedding: 2048, HeadCount: 16, KVHeadCount: 2}
	moe := dense
	moe.ExpertCount, moe.ExpertUsedCount = 128, 8

	full := Offload{Mode: "full", Devices: []string{"CUDA0"}, KVOnGPU: true}
	denseFull := estimateGenerationSpeed(snapshot, memory, full, guide, dense)
	moeFull := estimateGenerationSpeed(snapshot, memory, full, guide, moe)
	if !moeFull.Estimated || moeFull.MaxTokensPerSecond < 3*denseFull.MaxTokensPerSecond {
		t.Fatalf("MoE decode reads 8 of 128 experts: dense=%+v moe=%+v", denseFull, moeFull)
	}
	if !strings.Contains(moeFull.Reason, "8 of 128 routed experts") || strings.Contains(denseFull.Reason, "routed experts") {
		t.Fatalf("reasons: dense=%q moe=%q", denseFull.Reason, moeFull.Reason)
	}

	spill := Offload{Mode: "moe", GPULayers: 40, NCPUMoe: 20, Devices: []string{"CUDA0"}, KVOnGPU: true}
	moeSpill := estimateGenerationSpeed(snapshot, memory, spill, guide, moe)
	allActive := moe
	allActive.ExpertUsedCount = 0
	conservative := estimateGenerationSpeed(snapshot, memory, spill, guide, allActive)
	if !moeSpill.Estimated || moeSpill.MaxTokensPerSecond <= conservative.MaxTokensPerSecond {
		t.Fatalf("expert offload estimate must use active experts: active=%+v all=%+v", moeSpill, conservative)
	}
	if !strings.Contains(moeSpill.Reason, "8 of 128") || strings.Contains(conservative.Reason, "routed experts the router") {
		t.Fatalf("reasons: active=%q all=%q", moeSpill.Reason, conservative.Reason)
	}

	partial := Offload{Mode: "partial", GPULayers: 20, Devices: []string{"CUDA0"}, KVOnGPU: true}
	moePartial := estimateGenerationSpeed(snapshot, memory, partial, guide, moe)
	densePartial := estimateGenerationSpeed(snapshot, memory, partial, guide, dense)
	if moePartial.MaxTokensPerSecond <= densePartial.MaxTokensPerSecond {
		t.Fatalf("partial MoE offload reads fewer bytes than dense: moe=%+v dense=%+v", moePartial, densePartial)
	}

	if traffic := decodeTrafficFor(memory, Metadata{ExpertCount: 8, ExpertUsedCount: 8}); traffic.experts != 0 || traffic.activeRatio != 1 || traffic.note() != "" {
		t.Fatalf("every expert active is dense traffic: %+v", traffic)
	}
	if factor := (decodeTraffic{}).readFactor(); factor != 1 {
		t.Fatalf("empty traffic read factor=%f", factor)
	}
}

// TestAnalyzeRuntimeDropsLayoutThatDoesNotMatchModel pairs the Qwen4 tensor
// layout with a model of a different size. Demand estimation rejects that
// layout and sizes from the file, so the result must not claim layout-based
// sizing or high MoE confidence, and must explain the fallback.
func TestAnalyzeRuntimeDropsLayoutThatDoesNotMatchModel(t *testing.T) {
	path := extractQwen4ExpFixture(t)
	model := models.Model{ID: "qwen4", TotalBytes: qwen4ExpWeights / 2, ContextLength: 256000, Quantization: "Q6_K"}
	runtime := RuntimeConfig{GPUMode: "auto", Options: qwen4ExpInstanceOptions()}
	result := AnalyzeRuntime(model, path, dualRTX4060Ti(), 131072, nil, moeCapabilities(), runtime)
	if result.Confidence != "medium" || !strings.Contains(result.MetadataWarning, "fall back to GGUF file size") || !strings.Contains(result.MetadataWarning, "50.4 GiB") {
		t.Fatalf("a mismatched layout must cap MoE confidence and warn: confidence=%s warning=%q", result.Confidence, result.MetadataWarning)
	}
	if result.Memory.HostResidentBytes != 0 || strings.Contains(result.Offload.Reason, "GGUF tensor layout") {
		t.Fatalf("a mismatched layout must not be used for sizing: memory=%+v reason=%q", result.Memory, result.Offload.Reason)
	}
	legacy := AnalyzeWithCapabilities(model, path, dualRTX4060Ti(), 131072, nil, moeCapabilities())
	if legacy.Confidence != "medium" || legacy.MetadataWarning == "" {
		t.Fatalf("legacy analysis must also drop the layout: confidence=%s warning=%q", legacy.Confidence, legacy.MetadataWarning)
	}
	metadata, err := ReadMetadata(path)
	if err != nil {
		t.Fatal(err)
	}
	if kept := metadata.forWeights(qwen4ExpWeights); kept.Layout == nil || kept.LayoutWarning != "" {
		t.Fatalf("a matching layout is kept: %+v", kept)
	}
	if kept := metadata.forWeights(0); kept.Layout == nil {
		t.Fatal("an unknown model size keeps the layout")
	}
}

// TestEstimateMemoryCPUOnlyUsesCPUPlacement checks that CPU-only RAM includes the
// runtime overhead of a CPU placement, which covers every tensor. The GPU
// placement's overhead leaves out the host-resident embeddings and understated
// CPU-only RAM by about 1 GiB for this model.
func TestEstimateMemoryCPUOnlyUsesCPUPlacement(t *testing.T) {
	metadata, err := ReadMetadata(extractQwen4ExpFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	memory := estimateMemory(qwen4ExpWeights, 32768, metadata)
	runtime := runtimeMemory(qwen4ExpWeights, 0, 32768, metadata, nil)
	if memory.CPUOnlyRAMBytes != runtime.CPUOnlyRAMBytes {
		t.Fatalf("estimateMemory CPU-only=%d runtimeMemory CPU-only=%d", memory.CPUOnlyRAMBytes, runtime.CPUOnlyRAMBytes)
	}
	if overhead := memory.CPUOnlyRAMBytes - metadata.Layout.TensorBytes - memory.KVCacheBytes; overhead < metadata.Layout.TensorBytes/20 {
		t.Fatalf("CPU-only overhead=%d, want at least 5%% of %d tensor bytes", overhead, metadata.Layout.TensorBytes)
	}
	dense := estimateMemory(8*1024*layoutMiB, 32768, speedMetadata())
	if dense.CPUOnlyRAMBytes != dense.WeightsBytes+dense.KVCacheBytes+dense.RuntimeOverheadBytes {
		t.Fatalf("without a layout CPU-only RAM is weights, KV and overhead: %+v", dense)
	}
}

// TestRecommendOffloadRequiresHostResidentRAM: the input embeddings of a layout
// stay in system RAM in every GPU placement. A full offload whose VRAM fits must
// not be reported as fitting when RAM cannot hold those embeddings.
func TestRecommendOffloadRequiresHostResidentRAM(t *testing.T) {
	gib := int64(1024 * 1024 * 1024)
	memory := MemoryEstimate{
		WeightsBytes: 10 * gib, HostResidentBytes: 6 * gib, KVCacheBytes: gib, RuntimeOverheadBytes: gib / 4,
		FullOffloadVRAMBytes: 4*gib + gib + gib/4, CPUOnlyRAMBytes: 12 * gib,
	}
	metadata := Metadata{BlockCount: 40, Embedding: 4096, HeadCount: 32, KVHeadCount: 8}
	gpu := []hardware.GPU{{ID: "CUDA0", FreeBytes: 8 * gib, TotalBytes: 8 * gib}}

	fit, offload := recommendOffload(hardware.Snapshot{RAMAvailableBytes: 4 * gib, GPUs: gpu}, memory, metadata)
	if fit || offload.Mode == "full" {
		t.Fatalf("embeddings that do not fit in RAM must block every placement: fit=%v offload=%+v", fit, offload)
	}
	fit, offload = recommendOffload(hardware.Snapshot{RAMAvailableBytes: 32 * gib, GPUs: gpu}, memory, metadata)
	if !fit || offload.Mode != "full" {
		t.Fatalf("full offload with room for the embeddings: fit=%v offload=%+v", fit, offload)
	}
	// With little VRAM, only the 4 GiB of offloadable weights count toward the
	// layer fraction; the embeddings stay in the CPU share.
	small := []hardware.GPU{{ID: "CUDA0", FreeBytes: 3*gib + gib/4 + gib, TotalBytes: 8 * gib}}
	fit, offload = recommendOffload(hardware.Snapshot{RAMAvailableBytes: 32 * gib, GPUs: small}, memory, metadata)
	if !fit || offload.Mode != "partial" || offload.GPULayers != recommendedLayers(40, 0.5) {
		t.Fatalf("partial offload of the offloadable weights: fit=%v offload=%+v", fit, offload)
	}

	moe := metadata
	moe.ExpertCount = 64
	moeMemory := memory
	moeMemory.FullOffloadVRAMBytes = 64 * gib
	if fit, offload := recommendMoEOffload(hardware.Snapshot{RAMAvailableBytes: 4 * gib, GPUs: gpu}, moeMemory, moe); fit {
		t.Fatalf("expert offload must also keep the embeddings in RAM: %+v", offload)
	}
}
