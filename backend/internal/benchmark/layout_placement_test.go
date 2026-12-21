package benchmark

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/brantje/llamarack/backend/internal/ggufmeta"
	"github.com/brantje/llamarack/backend/internal/hardware"
	"github.com/brantje/llamarack/backend/internal/llamaconfig"
	"github.com/brantje/llamarack/backend/internal/llamacpp"
	"github.com/brantje/llamarack/backend/internal/recommendations"
	"github.com/brantje/llamarack/backend/internal/scheduler"
)

// TestBenchmarkReservationChecksWholeLayers uses two GPUs with 1100 MiB usable
// each and layers of 1400 and 400 MiB. The pooled VRAM would hold the model, but
// the 1400 MiB layer fits on neither GPU, so the benchmark must be refused like
// an Instance start instead of being admitted on pooled bytes.
func TestBenchmarkReservationChecksWholeLayers(t *testing.T) {
	const mib = int64(1024 * 1024)
	reserve := int64(1024) * mib
	layout := func(sizes ...int64) *ggufmeta.Layout {
		out := &ggufmeta.Layout{}
		for _, size := range sizes {
			out.Blocks = append(out.Blocks, ggufmeta.BlockLayout{DenseBytes: size * mib})
			out.TensorBytes += size * mib
		}
		return out
	}
	create := func(model *ggufmeta.Layout, gpuIDs ...string) (scheduler.ResourceLease, error) {
		hold := make(chan struct{})
		t.Cleanup(func() { close(hold) })
		s, _, ledger, _, cfg := testBenchmarkService(t, benchmarkTestExecutor{wait: hold})
		s.discoverCapabilities = func(context.Context, string) (Capabilities, error) {
			return testCapabilities(llamacpp.Option{Key: "n-gpu-layers", Kind: "integer"}, llamacpp.Option{Key: "device", Kind: "string"}, llamacpp.Option{Key: "tensor-split", Kind: "string"}), nil
		}
		modelSource := s.models.(*benchmarkTestModelSource)
		modelSource.item.TotalBytes = model.TensorBytes
		modelSource.inspection.ModelBytes = model.TensorBytes
		cfg.effective = llamaconfig.Effective{Values: map[string]string{"n-gpu-layers": "999"}, Sources: map[string]string{"n-gpu-layers": "instance"}}
		s.readMetadata = func(string) (recommendations.Metadata, error) {
			return recommendations.Metadata{BlockCount: int64(len(model.Blocks)), Layout: model}, nil
		}
		gpu := func(id string) hardware.GPU {
			return hardware.GPU{ID: id, TotalBytes: 1100*mib + reserve, FreeBytes: 1100*mib + reserve}
		}
		gpus := make([]hardware.GPU, 0, len(gpuIDs))
		for _, id := range gpuIDs {
			gpus = append(gpus, gpu(id))
		}
		s.hardware = benchmarkTestHardware{snapshot: hardware.Snapshot{GPUs: gpus, RAMTotalBytes: 8 << 30, RAMAvailableBytes: 8 << 30}}
		run, err := s.Create(context.Background(), "instance-1", nil)
		if err != nil {
			return scheduler.ResourceLease{}, err
		}
		lease, ok := ledger.GetByOwner(scheduler.ResourceOwner{Kind: scheduler.ResourceOwnerBenchmark, ID: run.ID})
		if !ok {
			t.Fatal("running benchmark must hold its reservation")
		}
		return lease, nil
	}

	if _, err := create(layout(1400, 400), "CUDA0", "CUDA1"); !errors.Is(err, ErrInsufficientResources) {
		t.Fatalf("a layer larger than every GPU must refuse the benchmark: err=%v", err)
	}
	// Each 600 MiB layer plus the 256 MiB overhead floor fits one GPU.
	lease, err := create(layout(600, 600), "CUDA0", "CUDA1")
	if err != nil {
		t.Fatalf("whole layers that fit must be admitted: err=%v", err)
	}
	want := []scheduler.GPUResourceDemand{{DeviceID: "CUDA0", Bytes: 856 * mib}, {DeviceID: "CUDA1", Bytes: 856 * mib}}
	if lease.Placement.TensorSplit != "1,2" || !reflect.DeepEqual(lease.Placement.DeviceDemand, want) {
		t.Fatalf("benchmark lease must use the layer placement: %+v", lease.Placement)
	}
}
