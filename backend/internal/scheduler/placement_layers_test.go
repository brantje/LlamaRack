package scheduler

import (
	"reflect"
	"strconv"
	"testing"

	"github.com/brantje/llamarack/backend/internal/ggufmeta"
	"github.com/brantje/llamarack/backend/internal/hardware"
)

func mibLayers(sizes ...int64) []LayerDemand {
	out := make([]LayerDemand, len(sizes))
	for i, size := range sizes {
		out[i] = LayerDemand{Bytes: size * testMiB, OverheadBytes: size * testMiB / 20}
	}
	return out
}

func layerRequest(layers []LayerDemand, fixed int64) PlacementRequest {
	return PlacementRequest{Layers: layers, FixedBytes: fixed, RequiredBytes: layerRangeDemand(layers, fixed)}
}

func gpuWithUsable(id string, usableMiB int64) hardware.GPU {
	free := usableMiB*testMiB + defaultVRAMReserveBytes
	return hardware.GPU{ID: id, TotalBytes: free, FreeBytes: free}
}

func TestPlanLayerPlacementSingleGPUFirst(t *testing.T) {
	request := layerRequest(mibLayers(1000, 1000, 500), 0)
	snapshot := hardware.Snapshot{GPUs: []hardware.GPU{gpuWithUsable("small", 1000), gpuWithUsable("big", 4000)}}
	placement, err := PlanPlacement(snapshot, request)
	if err != nil {
		t.Fatal(err)
	}
	if !placement.Fits || !reflect.DeepEqual(placement.Devices, []string{"big"}) || placement.TensorSplit != "" || placement.DeviceDemand != nil {
		t.Fatalf("single GPU placement=%+v", placement)
	}
}

func TestPlanLayerPlacementSplitsLayersByBytes(t *testing.T) {
	request := layerRequest(mibLayers(1000, 1000, 1000, 1000, 1000, 1000), 200*testMiB)
	snapshot := hardware.Snapshot{GPUs: []hardware.GPU{gpuWithUsable("CUDA1", 4000), gpuWithUsable("CUDA0", 4000)}}
	placement, err := PlanPlacement(snapshot, request)
	if err != nil {
		t.Fatal(err)
	}
	if !placement.Fits || !reflect.DeepEqual(placement.Devices, []string{"CUDA0", "CUDA1"}) || placement.TensorSplit != "3,3" {
		t.Fatalf("multi-GPU placement=%+v", placement)
	}
	// Three 1000 MiB layers need 150 MiB of overhead, raised to the 256 MiB per-device floor.
	want := []GPUResourceDemand{{DeviceID: "CUDA0", Bytes: 3000*testMiB + minRuntimeOverheadMiB + 200*testMiB}, {DeviceID: "CUDA1", Bytes: 3000*testMiB + minRuntimeOverheadMiB}}
	if !reflect.DeepEqual(placement.DeviceDemand, want) || placement.AvailableBytes != 8000*testMiB {
		t.Fatalf("device demand=%+v available=%d", placement.DeviceDemand, placement.AvailableBytes)
	}
}

func TestPlanLayerPlacementFallsBackToFillingInOrder(t *testing.T) {
	// The capacity-proportional split puts the 1800 MiB layer on the small GPU,
	// which overflows it; filling the large GPU first fits.
	request := layerRequest(mibLayers(2000, 2000, 1800, 1400), 0)
	snapshot := hardware.Snapshot{GPUs: []hardware.GPU{gpuWithUsable("A", 6100), gpuWithUsable("B", 3000)}}
	if counts := proportionalLayerCounts(request.Layers, []int64{6100 * testMiB, 3000 * testMiB}, 0); !reflect.DeepEqual(counts, []int{2, 2}) {
		t.Fatalf("proportional counts=%v", counts)
	}
	placement, err := PlanPlacement(snapshot, request)
	if err != nil {
		t.Fatal(err)
	}
	want := []GPUResourceDemand{{DeviceID: "A", Bytes: 6090 * testMiB}, {DeviceID: "B", Bytes: 1400*testMiB + minRuntimeOverheadMiB}}
	if !placement.Fits || placement.TensorSplit != "3,1" || !reflect.DeepEqual(placement.DeviceDemand, want) {
		t.Fatalf("fill-in-order placement=%+v", placement)
	}
}

func TestPlanLayerPlacementReportsNoFit(t *testing.T) {
	request := layerRequest(mibLayers(3000, 3000, 3000), 0)
	snapshot := hardware.Snapshot{GPUs: []hardware.GPU{gpuWithUsable("A", 3500), gpuWithUsable("B", 3500), {ID: "full", FreeBytes: testMiB}}}
	placement, err := PlanPlacement(snapshot, request)
	if err != nil {
		t.Fatal(err)
	}
	if placement.Fits || !reflect.DeepEqual(placement.Devices, []string{"A", "B"}) || placement.AvailableBytes != 7000*testMiB || placement.DeviceDemand != nil {
		t.Fatalf("no-fit placement=%+v", placement)
	}
}

func TestPlanManualLayerPlacement(t *testing.T) {
	layers := mibLayers(2000, 2000, 1800, 1400)
	snapshot := hardware.Snapshot{GPUs: []hardware.GPU{gpuWithUsable("A", 6100), gpuWithUsable("B", 3000), gpuWithUsable("C", 500)}}
	manual := func(split string, devices ...string) (Placement, error) {
		request := layerRequest(layers, 0)
		request.Mode, request.Devices, request.TensorSplit = "manual", devices, split
		return PlanPlacement(snapshot, request)
	}

	planned, err := manual("", "A", "B", "A")
	if err != nil || !planned.Fits || planned.TensorSplit != "3,1" || !reflect.DeepEqual(planned.Devices, []string{"A", "B"}) {
		t.Fatalf("manual without split=%+v err=%v", planned, err)
	}
	// An explicit split is honored with llama.cpp's layer mapping: 1,1 puts
	// the last two layers (3200 MiB plus overhead) on B, which does not fit.
	explicit, err := manual("1,1", "A", "B")
	if err != nil || explicit.Fits || explicit.TensorSplit != "1,1" || explicit.DeviceDemand[1].Bytes != 3200*testMiB+minRuntimeOverheadMiB {
		t.Fatalf("manual split=%+v err=%v", explicit, err)
	}
	reversed, err := manual("", "B", "A")
	if err != nil || !reversed.Fits || reversed.TensorSplit != "1,3" {
		t.Fatalf("manual device order decides the layer order: %+v err=%v", reversed, err)
	}
	tooSmall, err := manual("", "B", "C")
	if err != nil || tooSmall.Fits || tooSmall.TensorSplit != "" || len(tooSmall.DeviceDemand) != 2 {
		t.Fatalf("manual devices that cannot fit=%+v err=%v", tooSmall, err)
	}
	single, err := manual("", "A")
	if err != nil || single.Fits || single.DeviceDemand[0].Bytes != layerRangeDemand(layers, 0) {
		t.Fatalf("manual single device=%+v err=%v", single, err)
	}
	for name, devices := range map[string][]string{"none": nil, "unknown": {"A", "missing"}} {
		if _, err := manual("", devices...); err == nil {
			t.Fatalf("%s: manual placement must fail", name)
		}
	}
	if _, err := manual("1", "A", "B"); err == nil {
		t.Fatal("a split with the wrong device count must fail")
	}
}

func TestAssignLayersBySplitMatchesLlamaCpp(t *testing.T) {
	for _, test := range []struct {
		layers  int
		weights []float64
		want    []int
	}{
		{42, []float64{24, 18}, []int{24, 18}},
		{41, []float64{1, 1}, []int{21, 20}},
		{41, []float64{0, 1}, []int{0, 41}},
		{10, []float64{1, 1, 1}, []int{4, 3, 3}},
	} {
		if got := assignLayersBySplit(test.layers, test.weights); !reflect.DeepEqual(got, test.want) {
			t.Fatalf("assignLayersBySplit(%d, %v)=%v want %v", test.layers, test.weights, got, test.want)
		}
	}
}

func TestPartitionLayerEdgeCases(t *testing.T) {
	if _, _, ok := partitionLayers(mibLayers(100), []int64{testMiB, testMiB}, 0); ok {
		t.Fatal("fewer layers than devices cannot be partitioned")
	}
	if _, _, ok := partitionLayers(mibLayers(100), nil, 0); ok {
		t.Fatal("no devices cannot be partitioned")
	}
	if _, _, ok := partitionLayers(mibLayers(5000, 100), []int64{1000 * testMiB, 9000 * testMiB}, 0); ok {
		t.Fatal("a first layer larger than the first device cannot be partitioned")
	}
	demand := layerDemandsByCount(mibLayers(100, 100), []int{0, 2}, 50*testMiB)
	if demand[0] != 50*testMiB || demand[1] != 200*testMiB+minRuntimeOverheadMiB {
		t.Fatalf("fixed bytes stay on the first device: %v", demand)
	}
	if counts := proportionalLayerCounts(mibLayers(1000, 10), []int64{1000 * testMiB, testMiB}, 0); counts != nil {
		t.Fatalf("a device without layers is rejected: %v", counts)
	}
}

// TestPlanRuntimeUsesLayoutForMinimalExpertOffload checks the MoE search with
// a tensor layout: host-only embeddings never count against VRAM, the smallest
// sufficient --n-cpu-moe is chosen, and the split follows the per-layer bytes.
func TestPlanRuntimeUsesLayoutForMinimalExpertOffload(t *testing.T) {
	blocks := make([]ggufmeta.BlockLayout, 8)
	for i := range blocks {
		blocks[i] = ggufmeta.BlockLayout{ExpertBytes: 1000 * testMiB, DenseBytes: 100 * testMiB, KV: i%4 == 3, KeyWidth: 512, ValueWidth: 512}
	}
	layout := &ggufmeta.Layout{TensorBytes: 12000 * testMiB, InputBytes: 3000 * testMiB, OutputBytes: 200 * testMiB, Blocks: blocks}
	req := RuntimePlanRequest{
		Snapshot: hardware.Snapshot{
			RAMTotalBytes: 64 * 1024 * testMiB, RAMAvailableBytes: 48 * 1024 * testMiB,
			GPUs: []hardware.GPU{gpuWithUsable("CUDA0", 4000), gpuWithUsable("CUDA1", 4000)},
		},
		Demand: DemandInput{
			WeightsBytes: 12000 * testMiB, Context: 32768,
			Metadata: KVMetadata{BlockCount: 8, ExpertCount: 64, Embedding: 2048, HeadCount: 16, Layout: layout},
		},
		Placement:    PlacementRequest{Mode: "auto"},
		Capabilities: RuntimeCapabilities{NCPUMoe: true, CPUMoe: true, NoKVOffload: true, GPULayers: true},
	}
	plan, err := PlanRuntime(req)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Fits || plan.Mode != "moe" || plan.Options["cpu-moe"] != "" {
		t.Fatalf("expected partial expert offload, got %+v", plan)
	}
	chosen, err := strconv.ParseInt(plan.Options["n-cpu-moe"], 10, 64)
	if err != nil || chosen <= 0 || chosen >= 8 {
		t.Fatalf("n-cpu-moe=%q", plan.Options["n-cpu-moe"])
	}
	previous := demandFor(req.Demand, map[string]string{"n-cpu-moe": strconv.FormatInt(chosen-1, 10)})
	if placement, _ := planDemandPlacement(req.Placement, req.Snapshot, previous); placement.Fits {
		t.Fatalf("n-cpu-moe=%d is not the minimum", chosen)
	}
	if plan.Demand.HostRAMBytes != 3000*testMiB+chosen*1000*testMiB || plan.Demand.HostResidentBytes != 3000*testMiB {
		t.Fatalf("host RAM=%d resident=%d", plan.Demand.HostRAMBytes, plan.Demand.HostResidentBytes)
	}
	if len(plan.Placement.Devices) != 2 || len(plan.Placement.DeviceDemand) != 2 {
		t.Fatalf("placement=%+v", plan.Placement)
	}
	counts := 0
	for _, part := range []string{plan.Placement.TensorSplit[:1], plan.Placement.TensorSplit[2:]} {
		value, _ := strconv.Atoi(part)
		counts += value
	}
	if counts != 9 {
		t.Fatalf("tensor split %q must cover 8 blocks and the output layer", plan.Placement.TensorSplit)
	}

	ledger := NewLedger()
	lease, admitted, err := ledger.AcquireRuntime(RuntimeAcquireRequest{InstanceID: "moe", Snapshot: req.Snapshot, Plan: req})
	if err != nil || !admitted.Fits {
		t.Fatalf("admission=%+v err=%v", admitted, err)
	}
	if len(lease.GPUs) != 2 || lease.GPUs[0].Bytes != plan.Placement.DeviceDemand[0].Bytes || lease.GPUs[1].Bytes != plan.Placement.DeviceDemand[1].Bytes {
		t.Fatalf("lease must reserve the per-device layer demand: %+v vs %+v", lease.GPUs, plan.Placement.DeviceDemand)
	}
}

// TestPlanManualLayerPlacementReconsidersEarlierBoundaries puts a small GPU
// between two larger ones in manual device order. The proportional pass leaves
// the middle GPU empty and a one-pass greedy fill gives the first GPU three
// layers, so the 1200 MiB layer lands on the 600 MiB GPU and the plan is
// refused, although 2,1,2 fits.
func TestPlanManualLayerPlacementReconsidersEarlierBoundaries(t *testing.T) {
	snapshot := hardware.Snapshot{GPUs: []hardware.GPU{gpuWithUsable("A", 2000), gpuWithUsable("B", 600), gpuWithUsable("C", 1600)}}
	request := layerRequest(mibLayers(400, 200, 200, 1200, 100), 0)
	request.Mode, request.Devices = "manual", []string{"A", "B", "C"}
	placement, err := PlanPlacement(snapshot, request)
	if err != nil || !placement.Fits || placement.TensorSplit != "2,1,2" {
		t.Fatalf("placement=%+v err=%v", placement, err)
	}
	want := []GPUResourceDemand{{DeviceID: "A", Bytes: 856 * testMiB}, {DeviceID: "B", Bytes: 456 * testMiB}, {DeviceID: "C", Bytes: 1556 * testMiB}}
	if !reflect.DeepEqual(placement.DeviceDemand, want) {
		t.Fatalf("device demand=%+v", placement.DeviceDemand)
	}
	if counts := searchLayerPartition(mibLayers(400, 1200), []int64{1000 * testMiB, 1000 * testMiB}, 0); counts != nil {
		t.Fatalf("a layer larger than its device cannot fit: %v", counts)
	}
}
