package scheduler

import (
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/brantje/llamarack/backend/internal/hardware"
)

// planLayerPlacement places a demand that is known layer by layer. llama.cpp
// assigns whole layers to devices in --device order, so a device must hold its
// layers' weights, KV cache and runtime overhead; the first device also holds
// the fixed (companion) bytes. The returned tensor split is the number of
// layers per device, which llama.cpp maps back to exactly these layers.
func planLayerPlacement(snapshot hardware.Snapshot, request PlacementRequest, reserve int64, mode string) (Placement, error) {
	byID := make(map[string]hardware.GPU, len(snapshot.GPUs))
	for _, gpu := range snapshot.GPUs {
		byID[gpu.ID] = gpu
	}
	if mode == "manual" {
		return planManualLayerPlacement(byID, request, reserve)
	}

	gpus := append([]hardware.GPU(nil), snapshot.GPUs...)
	sort.Slice(gpus, func(i, j int) bool {
		left, right := usableVRAM(gpus[i], reserve), usableVRAM(gpus[j], reserve)
		if left != right {
			return left > right
		}
		return gpus[i].ID < gpus[j].ID
	})
	total := layerRangeDemand(request.Layers, request.FixedBytes)
	for _, gpu := range gpus {
		if usable := usableVRAM(gpu, reserve); usable >= total {
			return Placement{Devices: []string{gpu.ID}, RequiredBytes: request.RequiredBytes, AvailableBytes: usable, Fits: true}, nil
		}
	}

	ids := make([]string, 0, len(gpus))
	capacities := make([]int64, 0, len(gpus))
	available := int64(0)
	for _, gpu := range gpus {
		usable := usableVRAM(gpu, reserve)
		if usable <= 0 {
			continue
		}
		ids = append(ids, gpu.ID)
		capacities = append(capacities, usable)
		available += usable
	}
	for count := 2; count <= len(ids); count++ {
		counts, demand, ok := partitionLayers(request.Layers, capacities[:count], request.FixedBytes)
		if !ok {
			continue
		}
		pooled := int64(0)
		for _, capacity := range capacities[:count] {
			pooled += capacity
		}
		return Placement{
			Devices: append([]string(nil), ids[:count]...), TensorSplit: joinLayerCounts(counts),
			RequiredBytes: request.RequiredBytes, AvailableBytes: pooled,
			DeviceDemand: deviceDemandFor(ids[:count], demand), Fits: true,
		}, nil
	}
	return Placement{Devices: ids, RequiredBytes: request.RequiredBytes, AvailableBytes: available}, nil
}

func planManualLayerPlacement(byID map[string]hardware.GPU, request PlacementRequest, reserve int64) (Placement, error) {
	if len(request.Devices) == 0 {
		return Placement{}, errors.New("manual GPU placement requires at least one device")
	}
	placement := Placement{RequiredBytes: request.RequiredBytes}
	capacities := make([]int64, 0, len(request.Devices))
	seen := map[string]bool{}
	for _, id := range request.Devices {
		id = strings.TrimSpace(id)
		gpu, ok := byID[id]
		if !ok {
			return Placement{}, errors.New("configured GPU device is not available: " + id)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		usable := usableVRAM(gpu, reserve)
		placement.Devices = append(placement.Devices, id)
		placement.AvailableBytes += usable
		capacities = append(capacities, usable)
	}
	if len(placement.Devices) == 1 {
		total := layerRangeDemand(request.Layers, request.FixedBytes)
		placement.DeviceDemand = []GPUResourceDemand{{DeviceID: placement.Devices[0], Bytes: total}}
		placement.Fits = total <= capacities[0]
		return placement, nil
	}

	split := strings.TrimSpace(request.TensorSplit)
	if split == "" {
		if counts, demand, ok := partitionLayers(request.Layers, capacities, request.FixedBytes); ok {
			placement.TensorSplit = joinLayerCounts(counts)
			placement.DeviceDemand = deviceDemandFor(placement.Devices, demand)
			placement.Fits = true
			return placement, nil
		}
	}
	weights, err := strictTensorSplitWeights(split, len(placement.Devices))
	if err != nil {
		return Placement{}, err
	}
	placement.TensorSplit = split
	demand := layerDemandsByCount(request.Layers, assignLayersBySplit(len(request.Layers), weights), request.FixedBytes)
	placement.DeviceDemand = deviceDemandFor(placement.Devices, demand)
	placement.Fits = fitsCapacities(demand, capacities)
	return placement, nil
}

// partitionLayers splits layers into contiguous runs, one per device in the
// given order. It first tries a split proportional to device capacity and
// otherwise searches every contiguous split, so it finds a fitting split
// whenever one exists. Every device receives at least one layer.
func partitionLayers(layers []LayerDemand, capacities []int64, fixed int64) ([]int, []int64, bool) {
	devices := len(capacities)
	if devices == 0 || len(layers) < devices {
		return nil, nil, false
	}
	if counts := proportionalLayerCounts(layers, capacities, fixed); counts != nil {
		demand := layerDemandsByCount(layers, counts, fixed)
		if fitsCapacities(demand, capacities) {
			return counts, demand, true
		}
	}
	counts := searchLayerPartition(layers, capacities, fixed)
	if counts == nil {
		return nil, nil, false
	}
	return counts, layerDemandsByCount(layers, counts, fixed), true
}

// searchLayerPartition finds contiguous layer counts, at least one per device
// in order, whose demand fits each device. reach[d][j] records that devices
// before d can hold the first j layers; from[d][j] is where device d-1 started.
// It returns nil when no split fits.
func searchLayerPartition(layers []LayerDemand, capacities []int64, fixed int64) []int {
	total, devices := len(layers), len(capacities)
	bytes := make([]int64, total+1)
	overhead := make([]int64, total+1)
	for i, layer := range layers {
		bytes[i+1] = bytes[i] + layer.Bytes
		overhead[i+1] = overhead[i] + layer.OverheadBytes
	}
	rangeDemand := func(start, end int, deviceFixed int64) int64 {
		rangeOverhead := overhead[end] - overhead[start]
		if rangeOverhead < minRuntimeOverheadMiB {
			rangeOverhead = minRuntimeOverheadMiB
		}
		return bytes[end] - bytes[start] + rangeOverhead + deviceFixed
	}
	reach := make([][]bool, devices+1)
	from := make([][]int, devices+1)
	for d := range reach {
		reach[d] = make([]bool, total+1)
		from[d] = make([]int, total+1)
	}
	reach[0][0] = true
	for d := 0; d < devices; d++ {
		deviceFixed := int64(0)
		if d == 0 {
			deviceFixed = fixed
		}
		// Leave at least one layer for every later device.
		last := total - (devices - 1 - d)
		for start := d; start < last; start++ {
			if !reach[d][start] {
				continue
			}
			for end := start + 1; end <= last; end++ {
				if rangeDemand(start, end, deviceFixed) > capacities[d] {
					break
				}
				if !reach[d+1][end] {
					reach[d+1][end], from[d+1][end] = true, start
				}
			}
		}
	}
	if !reach[devices][total] {
		return nil
	}
	counts := make([]int, devices)
	end := total
	for d := devices; d > 0; d-- {
		start := from[d][end]
		counts[d-1] = end - start
		end = start
	}
	return counts
}

// proportionalLayerCounts places each layer on the device whose share of the
// pooled capacity contains the layer's midpoint. It returns nil when a device
// would receive no layer.
func proportionalLayerCounts(layers []LayerDemand, capacities []int64, fixed int64) []int {
	capacityTotal := 0.0
	for _, capacity := range capacities {
		capacityTotal += float64(capacity)
	}
	demandTotal := float64(fixed)
	for _, layer := range layers {
		demandTotal += float64(layer.Bytes + layer.OverheadBytes)
	}
	bounds := make([]float64, len(capacities))
	cumulative := 0.0
	for i, capacity := range capacities {
		cumulative += float64(capacity)
		bounds[i] = demandTotal * cumulative / capacityTotal
	}
	counts := make([]int, len(capacities))
	device := 0
	running := float64(fixed)
	for _, layer := range layers {
		size := float64(layer.Bytes + layer.OverheadBytes)
		for device < len(capacities)-1 && running+size/2 > bounds[device] {
			device++
		}
		counts[device]++
		running += size
	}
	for _, count := range counts {
		if count == 0 {
			return nil
		}
	}
	return counts
}

// assignLayersBySplit reproduces llama.cpp's layer-to-device mapping for a
// tensor split: layer i goes to the first device whose cumulative share exceeds
// i/layers. It is computed in float32 like llama.cpp.
func assignLayersBySplit(layers int, weights []float64) []int {
	cumulative := make([]float32, len(weights))
	sum := float32(0)
	for i, weight := range weights {
		sum += float32(weight)
		cumulative[i] = sum
	}
	for i := range cumulative {
		cumulative[i] /= sum
	}
	counts := make([]int, len(weights))
	for layer := 0; layer < layers; layer++ {
		position := float32(layer) / float32(layers)
		device := sort.Search(len(cumulative), func(i int) bool { return cumulative[i] > position })
		if device >= len(counts) {
			device = len(counts) - 1
		}
		counts[device]++
	}
	return counts
}

// layerRangeDemand is the memory a device needs for a run of layers: their
// bytes, their runtime overhead (at least the per-device minimum) and fixed bytes.
func layerRangeDemand(layers []LayerDemand, fixed int64) int64 {
	bytes, overhead := int64(0), int64(0)
	for _, layer := range layers {
		bytes += layer.Bytes
		overhead += layer.OverheadBytes
	}
	if overhead < minRuntimeOverheadMiB {
		overhead = minRuntimeOverheadMiB
	}
	return bytes + overhead + fixed
}

func layerDemandsByCount(layers []LayerDemand, counts []int, fixed int64) []int64 {
	out := make([]int64, len(counts))
	start := 0
	for device, count := range counts {
		if count == 0 {
			continue
		}
		deviceFixed := int64(0)
		if device == 0 {
			deviceFixed = fixed
		}
		out[device] = layerRangeDemand(layers[start:start+count], deviceFixed)
		start += count
	}
	if counts[0] == 0 {
		out[0] += fixed
	}
	return out
}

func fitsCapacities(demand, capacities []int64) bool {
	for i, required := range demand {
		if required > capacities[i] {
			return false
		}
	}
	return true
}

func deviceDemandFor(ids []string, demand []int64) []GPUResourceDemand {
	out := make([]GPUResourceDemand, len(ids))
	for i, id := range ids {
		out[i] = GPUResourceDemand{DeviceID: id, Bytes: demand[i]}
	}
	return out
}

func joinLayerCounts(counts []int) string {
	parts := make([]string, len(counts))
	for i, count := range counts {
		parts[i] = strconv.Itoa(count)
	}
	return strings.Join(parts, ",")
}
