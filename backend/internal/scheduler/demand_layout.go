package scheduler

import (
	"math"
	"strconv"
	"strings"

	"github.com/brantje/llamarack/backend/internal/ggufmeta"
)

const (
	// defaultParallelSlots is what llama-server's --parallel auto resolves to.
	defaultParallelSlots = int64(4)
	defaultUBatchSize    = int64(512)
	// indexerKeyElementBytes is the cached sparse-attention indexer key size (F16).
	indexerKeyElementBytes = int64(2)
	runtimeOverheadShare   = 0.05
	// layoutWeightSlackShare bounds how far a tensor layout's payload may differ
	// from the weight size before the layout is treated as stale.
	layoutWeightSlackShare = 0.05
	minLayoutWeightSlack   = 64 * demandMiB
)

// demandLayout returns the tensor layout to estimate from, or nil when the
// layout is missing or does not describe the weights being estimated.
func demandLayout(in DemandInput) *ggufmeta.Layout {
	if !LayoutMatchesWeights(in.Metadata.Layout, in.WeightsBytes) {
		return nil
	}
	return in.Metadata.Layout
}

// LayoutMatchesWeights reports whether demand estimation uses layout for a
// model of the given weight size: the layout must have blocks and tensors, and
// its tensor bytes must be within 5% (at least 64 MiB) of a known weight size.
func LayoutMatchesWeights(layout *ggufmeta.Layout, weights int64) bool {
	if layout == nil || len(layout.Blocks) == 0 || layout.TensorBytes <= 0 {
		return false
	}
	if weights <= 0 {
		return true
	}
	slack := int64(float64(weights) * layoutWeightSlackShare)
	if slack < minLayoutWeightSlack {
		slack = minLayoutWeightSlack
	}
	difference := layout.TensorBytes - weights
	if difference < 0 {
		difference = -difference
	}
	return difference <= slack
}

// estimateLayoutDemand mirrors how llama.cpp places a model: input embeddings
// stay in host RAM, the last -ngl layers (output layer last) go to GPU, the
// routed experts of the first --n-cpu-moe blocks stay in host RAM, and each
// block's KV cache and recurrent state follow the block unless KV offload is off.
func estimateLayoutDemand(in DemandInput, layout *ggufmeta.Layout) ResourceDemand {
	blocks := int64(len(layout.Blocks))
	weights := in.WeightsBytes
	if weights <= 0 {
		weights = layout.TensorBytes
	}
	companion := in.CompanionBytes
	if companion < 0 {
		companion = 0
	}
	offloaded, cpuOnly := layoutOffloadedLayers(in.Options, blocks)
	gpuStart := blocks + 1 - offloaded
	cpuMoe := int64(0)
	if count, ok := cpuMoeBlocks(in.Options, blocks); ok {
		cpuMoe = count
	}
	kvGPU := kvOnGPU(in.Options, cpuOnly)
	cache := layerCacheSizer{
		layout:     layout,
		perToken:   kvBytesPerToken(in.Metadata, in.Options),
		keyBytes:   cacheElementBytes(in.Options, "cache-type-k"),
		valueBytes: cacheElementBytes(in.Options, "cache-type-v"),
		context:    demandContext(in),
		slots:      positiveIntOption(in.Options, "parallel", defaultParallelSlots),
		ubatch:     positiveIntOption(in.Options, "ubatch-size", defaultUBatchSize),
		swaFull:    optionEnabled(in.Options, "swa-full"),
	}

	var host, cacheTotal, gpuCache, unitOverhead int64
	units := make([]LayerDemand, 0, offloaded)
	for index, block := range layout.Blocks {
		layer := int64(index)
		layerCache := cache.bytes(block)
		cacheTotal += layerCache
		if cpuOnly || layer < gpuStart {
			host += block.DenseBytes + block.ExpertBytes + layerCache
			continue
		}
		layerWeights := block.DenseBytes
		if layer < cpuMoe {
			host += block.ExpertBytes
		} else {
			layerWeights += block.ExpertBytes
		}
		unit := LayerDemand{Bytes: layerWeights, OverheadBytes: runtimeOverheadFor(layerWeights)}
		if kvGPU {
			unit.Bytes += layerCache
			gpuCache += layerCache
		} else {
			host += layerCache
		}
		units = append(units, unit)
		unitOverhead += unit.OverheadBytes
	}
	if !cpuOnly && gpuStart <= blocks {
		unit := LayerDemand{Bytes: layout.OutputBytes, OverheadBytes: runtimeOverheadFor(layout.OutputBytes)}
		units = append(units, unit)
		unitOverhead += unit.OverheadBytes
	} else {
		host += layout.OutputBytes
	}
	host += layout.InputBytes

	demand := ResourceDemand{
		WeightsBytes:      weights + companion,
		KVCacheBytes:      cacheTotal,
		HostResidentBytes: layout.InputBytes,
		Confidence:        demandConfidence(in.Metadata, in.MetadataErr),
	}
	if cpuOnly {
		overhead := runtimeOverheadFor(layout.TensorBytes)
		if overhead < minRuntimeOverheadMiB {
			overhead = minRuntimeOverheadMiB
		}
		demand.RuntimeOverheadBytes = overhead
		demand.HostRAMBytes = host + companion + overhead
		return demand
	}
	overhead := unitOverhead
	if overhead < minRuntimeOverheadMiB {
		overhead = minRuntimeOverheadMiB
	}
	layerBytes := int64(0)
	for _, unit := range units {
		layerBytes += unit.Bytes
	}
	demand.RuntimeOverheadBytes = overhead
	demand.HostRAMBytes = host
	if strings.EqualFold(strings.TrimSpace(optionValue(in.Options, "split-mode")), "row") {
		// A row split divides every weight matrix across the GPUs by rows and
		// keeps the KV cache and other buffers on the main GPU, so no layer has
		// to fit a single device and placement checks pooled VRAM instead.
		demand.GPUSplittableBytes = layerBytes - gpuCache
		demand.GPUFixedBytes = companion + gpuCache + overhead
	} else {
		demand.GPUSplittableBytes = layerBytes + overhead
		demand.GPUFixedBytes = companion
		demand.GPULayers = units
	}
	if vram := demand.GPUSplittableBytes + demand.GPUFixedBytes; vram > 0 {
		demand.GPU = []GPUResourceDemand{{Bytes: vram}}
	}
	return demand
}

type layerCacheSizer struct {
	layout *ggufmeta.Layout
	// perToken is the metadata K+V size per token, used when a block's K/V
	// widths are not known from its tensors.
	perToken   int64
	keyBytes   int64
	valueBytes int64
	context    int64
	slots      int64
	ubatch     int64
	swaFull    bool
}

// bytes is the KV cache plus recurrent state one block allocates. Sliding-window
// blocks only keep the window for each sequence plus one micro-batch.
func (s layerCacheSizer) bytes(block ggufmeta.BlockLayout) int64 {
	total := int64(0)
	if block.KV {
		cells := s.context
		if block.SlidingWindow && s.layout.SlidingWindow > 0 && !s.swaFull {
			if window := s.layout.SlidingWindow*s.slots + s.ubatch; window < cells {
				cells = window
			}
		}
		total += cells * s.blockPerToken(block)
		if s.layout.IndexerKeyLength > 0 {
			total += cells * s.layout.IndexerKeyLength * indexerKeyElementBytes
		}
	}
	if block.Recurrent {
		total += s.layout.RecurrentStateBytes * s.slots
	}
	return total
}

// blockPerToken is the K+V cache size per token of one block. Tensor shapes
// capture per-layer KV head counts and head sizes (for example the different
// sliding-window and global attention shapes of Gemma models); a block without
// a V projection shares K and V, which is counted twice to stay conservative.
func (s layerCacheSizer) blockPerToken(block ggufmeta.BlockLayout) int64 {
	if block.KeyWidth <= 0 {
		return s.perToken
	}
	valueWidth := block.ValueWidth
	if valueWidth <= 0 {
		valueWidth = block.KeyWidth
	}
	return block.KeyWidth*s.keyBytes + valueWidth*s.valueBytes
}

// layoutOffloadedLayers returns how many layer positions llama.cpp offloads:
// blocks plus the output layer, counted from the end. An unset, "auto", "all" or
// negative -ngl offloads everything; 0 keeps the model on the CPU.
func layoutOffloadedLayers(options map[string]string, blocks int64) (int64, bool) {
	all := blocks + 1
	raw := strings.ToLower(strings.TrimSpace(gpuLayerOptionValue(options)))
	if raw == "" || raw == "auto" || raw == "all" {
		return all, false
	}
	layers, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || layers < 0 {
		return all, false
	}
	if layers == 0 {
		return 0, true
	}
	if layers > all {
		layers = all
	}
	return layers, false
}

func runtimeOverheadFor(gpuWeights int64) int64 {
	if gpuWeights <= 0 {
		return 0
	}
	return int64(math.Ceil(float64(gpuWeights) * runtimeOverheadShare))
}

func positiveIntOption(options map[string]string, key string, fallback int64) int64 {
	value, err := strconv.ParseInt(strings.TrimSpace(optionValue(options, key)), 10, 64)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}
