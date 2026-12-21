package scheduler

import (
	"math"
	"strconv"
	"strings"

	"github.com/brantje/llamarack/backend/internal/ggufmeta"
)

const (
	demandMiB             = int64(1024 * 1024)
	defaultDemandContext  = 4096
	minRuntimeOverheadMiB = 256 * demandMiB
)

type GPUResourceDemand struct {
	DeviceID string
	Bytes    int64
}

type ResourceDemand struct {
	HostRAMBytes         int64
	WeightsBytes         int64
	KVCacheBytes         int64
	RuntimeOverheadBytes int64
	GPUSplittableBytes   int64
	GPUFixedBytes        int64
	// HostResidentBytes are tensors llama.cpp always keeps in host RAM (input
	// token and per-layer embeddings), whatever the offload settings.
	HostResidentBytes int64
	// GPULayers lists the offloaded layers in llama.cpp order, the output layer
	// last. It is only set when demand comes from a GGUF tensor layout.
	GPULayers  []LayerDemand
	GPU        []GPUResourceDemand
	Confidence string
}

// LayerDemand is the GPU memory one offloaded layer needs on its device.
type LayerDemand struct {
	// Bytes are the layer's weights plus its KV cache and recurrent state.
	Bytes int64
	// OverheadBytes is the runtime compute overhead attributed to the layer.
	OverheadBytes int64
}

func (d ResourceDemand) VRAMBytes() int64 {
	total := int64(0)
	for _, gpu := range d.GPU {
		total += gpu.Bytes
	}
	return total
}

type KVMetadata struct {
	Architecture  string
	ContextLength int64
	BlockCount    int64
	Embedding     int64
	HeadCount     int64
	KVHeadCount   int64
	KeyLength     int64
	ValueLength   int64
	ExpertCount   int64
	// ExpertUsedCount is the number of routed experts active per token.
	ExpertUsedCount int64
	// FullAttentionInterval and NextNLayers describe hybrid recurrent models
	// (one full-attention block per interval, plus MTP blocks) when no tensor
	// layout is available.
	FullAttentionInterval int64
	NextNLayers           int64
	// Layout is the GGUF tensor layout. When it is present and consistent with
	// the weight size, demand is computed per layer instead of from file size.
	Layout *ggufmeta.Layout
}

type DemandInput struct {
	// WeightsBytes is the primary model GGUF size. CompanionBytes tracks
	// auxiliary artifacts separately so spill math never treats them as layers.
	WeightsBytes   int64
	CompanionBytes int64
	Context      int64
	Metadata     KVMetadata
	MetadataErr  error
	Options      map[string]string
}

func EstimateDemand(in DemandInput) ResourceDemand {
	if layout := demandLayout(in); layout != nil {
		return estimateLayoutDemand(in, layout)
	}
	weights := in.WeightsBytes
	if weights < 0 {
		weights = 0
	}
	companion := in.CompanionBytes
	if companion < 0 {
		companion = 0
	}
	totalWeights := weights + companion
	context := demandContext(in)
	overhead := int64(math.Ceil(float64(totalWeights) * 0.05))
	if overhead < minRuntimeOverheadMiB {
		overhead = minRuntimeOverheadMiB
	}
	kv := estimateKVBytes(context, in.Metadata, in.Options)
	fraction, cpuOnly := gpuOffloadFraction(in.Options, in.Metadata.BlockCount)
	kvGPU := kvOnGPU(in.Options, cpuOnly)

	weightsGPU := int64(math.Round(float64(weights) * fraction))
	if weightsGPU < 0 {
		weightsGPU = 0
	}
	if weightsGPU > weights {
		weightsGPU = weights
	}
	if !cpuOnly {
		if cpuMoe, ok := cpuMoeBlocks(in.Options, in.Metadata.BlockCount); ok && in.Metadata.ExpertCount > 0 {
			gpuLayers := gpuLayerCount(in.Metadata.BlockCount, fraction, cpuOnly)
			_, hostWeights := CombinedMoEWeightDistribution(weights, in.Metadata.BlockCount, gpuLayers, cpuMoe, in.Metadata.ExpertCount)
			weightsGPU = weights - hostWeights
		}
	}
	kvGPUBytes, kvRAMBytes := kv, int64(0)
	if !kvGPU {
		kvGPUBytes, kvRAMBytes = 0, kv
	}
	overheadGPU, overheadRAM := overhead, int64(0)
	if cpuOnly {
		overheadGPU, overheadRAM = 0, overhead
	}

	companionGPU, companionRAM := companion, int64(0)
	if cpuOnly {
		companionGPU, companionRAM = 0, companion
	}
	demand := ResourceDemand{
		WeightsBytes:         totalWeights,
		KVCacheBytes:         kv,
		RuntimeOverheadBytes: overhead,
		HostRAMBytes:         (weights - weightsGPU) + companionRAM + kvRAMBytes + overheadRAM,
		GPUSplittableBytes:   weightsGPU,
		GPUFixedBytes:        companionGPU + kvGPUBytes + overheadGPU,
		Confidence:           demandConfidence(in.Metadata, in.MetadataErr),
	}
	vram := weightsGPU + companionGPU + kvGPUBytes + overheadGPU
	if vram > 0 {
		demand.GPU = []GPUResourceDemand{{Bytes: vram}}
	}
	return demand
}

// ExpertWeightShare estimates the routed-expert share of GGUF weight bytes.
// It is intentionally conservative until tensor-directory accounting is added.
func ExpertWeightShare(expertCount int64) float64 {
	if expertCount > 1 {
		return math.Min(0.85, float64(expertCount-1)/float64(expertCount))
	}
	return 0.75
}

// MoEWeightDistribution estimates how many weight bytes remain on GPU when
// routed experts from cpuMoeBlocks transformer blocks are placed in host RAM.
func MoEWeightDistribution(weights, blockCount, cpuMoeBlocks, expertCount int64) (gpuWeights, hostWeights int64) {
	if weights <= 0 {
		return 0, 0
	}
	if blockCount <= 0 || cpuMoeBlocks <= 0 || expertCount <= 0 {
		return weights, 0
	}
	if cpuMoeBlocks > blockCount {
		cpuMoeBlocks = blockCount
	}
	share := ExpertWeightShare(expertCount)
	hostWeights = int64(math.Round(float64(weights) * share * float64(cpuMoeBlocks) / float64(blockCount)))
	if hostWeights < 0 {
		hostWeights = 0
	}
	if hostWeights > weights {
		hostWeights = weights
	}
	return weights - hostWeights, hostWeights
}

// CombinedMoEWeightDistribution estimates GPU/host weight bytes when partial
// n-gpu-layers and n-cpu-moe overlap. Full CPU-resident layers count as whole
// weights; routed-expert spill is added only for MoE blocks that would otherwise
// stay on GPU.
func CombinedMoEWeightDistribution(weights, blockCount, gpuLayers, cpuMoeBlocks, expertCount int64) (gpuWeights, hostWeights int64) {
	if weights <= 0 {
		return 0, 0
	}
	if blockCount <= 0 {
		return weights, 0
	}
	if gpuLayers < 0 {
		gpuLayers = 0
	}
	if gpuLayers > blockCount {
		gpuLayers = blockCount
	}
	if cpuMoeBlocks < 0 {
		cpuMoeBlocks = 0
	}
	if cpuMoeBlocks > blockCount {
		cpuMoeBlocks = blockCount
	}
	fullCPUBlocks := blockCount - gpuLayers
	moeExtra := cpuMoeBlocks - fullCPUBlocks
	if moeExtra < 0 {
		moeExtra = 0
	}
	hostWeights = int64(math.Round(float64(weights) * float64(fullCPUBlocks) / float64(blockCount)))
	if moeExtra > 0 && expertCount > 0 {
		share := ExpertWeightShare(expertCount)
		hostWeights += int64(math.Round(float64(weights) * share * float64(moeExtra) / float64(blockCount)))
	}
	if hostWeights < 0 {
		hostWeights = 0
	}
	if hostWeights > weights {
		hostWeights = weights
	}
	return weights - hostWeights, hostWeights
}

func gpuLayerCount(blockCount int64, fraction float64, cpuOnly bool) int64 {
	if cpuOnly || blockCount <= 0 {
		return 0
	}
	if fraction >= 1 {
		return blockCount
	}
	if fraction <= 0 {
		return 0
	}
	return int64(math.Round(float64(blockCount) * fraction))
}

func cpuMoeBlocks(options map[string]string, blockCount int64) (int64, bool) {
	if blockCount <= 0 {
		return 0, false
	}
	if optionEnabled(options, "cpu-moe") {
		return blockCount, true
	}
	raw := strings.TrimSpace(optionValue(options, "n-cpu-moe"))
	if raw == "" {
		return 0, false
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 0 || value > blockCount {
		return 0, false
	}
	return value, true
}

func optionEnabled(options map[string]string, key string) bool {
	switch strings.ToLower(strings.TrimSpace(optionValue(options, key))) {
	case "true", "1", "yes", "on":
		return true
	default:
		return false
	}
}

func demandContext(in DemandInput) int64 {
	context := in.Context
	if context <= 0 {
		context = parseContextOption(in.Options)
	}
	if context <= 0 {
		context = defaultDemandContext
	}
	return context
}

func estimateKVBytes(context int64, m KVMetadata, options map[string]string) int64 {
	if context <= 0 || m.BlockCount <= 0 {
		return 0
	}
	return context * attentionLayerCount(m) * kvBytesPerToken(m, options)
}

// attentionLayerCount is the number of blocks with a KV cache when only GGUF
// metadata is available. Hybrid recurrent models declare one full-attention
// block per interval; their MTP blocks always use full attention.
func attentionLayerCount(m KVMetadata) int64 {
	if m.FullAttentionInterval <= 0 || m.NextNLayers < 0 || m.NextNLayers > m.BlockCount {
		return m.BlockCount
	}
	return (m.BlockCount-m.NextNLayers)/m.FullAttentionInterval + m.NextNLayers
}

// kvBytesPerToken is the K+V cache size of one attention block for one token.
func kvBytesPerToken(m KVMetadata, options map[string]string) int64 {
	if m.Embedding <= 0 || m.HeadCount <= 0 {
		return 0
	}
	kvHeads := m.KVHeadCount
	if kvHeads <= 0 {
		kvHeads = m.HeadCount
	}
	headDim := m.Embedding / m.HeadCount
	keyDim, valueDim := m.KeyLength, m.ValueLength
	if keyDim <= 0 {
		keyDim = headDim
	}
	if valueDim <= 0 {
		valueDim = headDim
	}
	if headDim <= 0 || keyDim <= 0 || valueDim <= 0 {
		return 0
	}
	keyBytes := cacheElementBytes(options, "cache-type-k")
	valueBytes := cacheElementBytes(options, "cache-type-v")
	return kvHeads * (keyDim*keyBytes + valueDim*valueBytes)
}

func cacheElementBytes(options map[string]string, key string) int64 {
	value := strings.ToLower(strings.TrimSpace(optionValue(options, key)))
	switch value {
	case "":
		return 2
	case "f32":
		return 4
	case "f16", "bf16":
		return 2
	case "q8_0", "q8_1", "q6_k", "q5_0", "q5_1", "q5_k", "q4_0", "q4_1", "q4_k", "q3_k", "q2_k":
		return 1
	default:
		return 2
	}
}

func gpuOffloadFraction(options map[string]string, blockCount int64) (float64, bool) {
	raw := optionValue(options, "gpu-layers")
	if raw == "" {
		raw = optionValue(options, "n-gpu-layers")
	}
	if strings.TrimSpace(raw) == "" {
		return 1, false
	}
	layers, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 1, false
	}
	if layers < 0 {
		return 1, false
	}
	if layers == 0 {
		return 0, true
	}
	if blockCount <= 0 || layers >= blockCount {
		return 1, false
	}
	return float64(layers) / float64(blockCount), false
}

func kvOnGPU(options map[string]string, cpuOnly bool) bool {
	if cpuOnly {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(optionValue(options, "no-kv-offload"))) {
	case "true", "1", "yes":
		return false
	default:
		return true
	}
}

func parseContextOption(options map[string]string) int64 {
	raw := strings.TrimSpace(optionValue(options, "ctx-size"))
	if raw == "" {
		return 0
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0
	}
	return value
}

func optionValue(options map[string]string, key string) string {
	if options == nil {
		return ""
	}
	if value, ok := options[key]; ok {
		return value
	}
	return options["--"+key]
}

func demandConfidence(m KVMetadata, err error) string {
	if err == nil && m.BlockCount > 0 && m.Embedding > 0 && m.HeadCount > 0 {
		return "high"
	}
	if m.Architecture != "" || m.ContextLength > 0 || m.BlockCount > 0 {
		return "medium"
	}
	return "low"
}
