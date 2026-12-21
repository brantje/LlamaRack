package ggufmeta

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	maxLayoutTensorCount  = uint64(1 << 20)
	maxLayoutBlocks       = 4096
	maxLayoutShards       = 1024
	maxTensorNameBytes    = uint64(4096)
	maxLayoutPatternLen   = uint64(maxLayoutBlocks)
	defaultGGUFAlignment  = uint64(32)
	recurrentStateElement = int64(4) // llama.cpp keeps recurrent r/s state in F32
	layoutCacheCapacity   = 64
)

// Layout summarizes a GGUF tensor directory by the placement classes llama.cpp
// uses when it loads a model. It is derived from tensor descriptors only; tensor
// payloads are never read. A Layout returned by ReadLayout is shared and must be
// treated as read-only.
type Layout struct {
	// TensorBytes is the payload size of every tensor across all shards.
	TensorBytes int64
	// InputBytes are input-layer tensors (token and per-layer token embeddings)
	// that llama.cpp always keeps in host memory.
	InputBytes int64
	// OutputBytes are output-layer tensors, offloaded with the last GPU layer. It
	// includes the duplicated token embedding when the output head is tied.
	OutputBytes int64
	// Blocks describes each transformer block in llama.cpp layer order.
	Blocks []BlockLayout
	// SlidingWindow is the attention window of sliding-window blocks.
	SlidingWindow int64
	// IndexerKeyLength is the sparse-attention indexer key width cached per KV block.
	IndexerKeyLength int64
	// RecurrentStateBytes is the recurrent (SSM / linear-attention) state of one
	// recurrent block for one sequence.
	RecurrentStateBytes int64
	// Shards is the number of GGUF files the layout was read from.
	Shards int
}

// BlockLayout describes one transformer block.
type BlockLayout struct {
	fusedQKV bool

	// ExpertBytes are routed-expert tensors, the tensors --cpu-moe and
	// --n-cpu-moe keep in host memory.
	ExpertBytes int64
	// DenseBytes are every other tensor of the block.
	DenseBytes int64
	// KV reports that the block owns an attention KV cache.
	KV bool
	// SlidingWindow reports that the block's KV cache is limited to the window.
	SlidingWindow bool
	// Recurrent reports that the block owns recurrent state.
	Recurrent bool
	// KeyWidth and ValueWidth are the K and V cache elements per token
	// (n_embd_k_gqa / n_embd_v_gqa), taken from the attn_k and attn_v shapes.
	// They are zero when the block has no separate K/V projection.
	KeyWidth   int64
	ValueWidth int64
}

// ggmlTypeSize lists block element counts and block byte sizes per ggml type.
var ggmlTypeSize = map[uint32][2]int64{
	0: {1, 4}, 1: {1, 2}, 2: {32, 18}, 3: {32, 20}, 6: {32, 22}, 7: {32, 24}, 8: {32, 34}, 9: {32, 36},
	10: {256, 84}, 11: {256, 110}, 12: {256, 144}, 13: {256, 176}, 14: {256, 210}, 15: {256, 292},
	16: {256, 66}, 17: {256, 74}, 18: {256, 98}, 19: {256, 50}, 20: {32, 18}, 21: {256, 110}, 22: {256, 82},
	23: {256, 136}, 24: {1, 1}, 25: {1, 2}, 26: {1, 4}, 27: {1, 8}, 28: {1, 8}, 29: {256, 56}, 30: {1, 2},
	34: {256, 54}, 35: {256, 66}, 39: {32, 17},
}

// slidingWindowPeriods mirrors llama.cpp's set_swa_pattern(n) for architectures
// whose GGUFs do not carry an explicit per-layer sliding-window pattern: in each
// group of n layers the last one uses full attention.
var slidingWindowPeriods = map[string]int64{
	"gemma2": 2, "gemma3": 6, "gemma3n": 5, "gpt-oss": 2, "cohere2": 4,
}

// expertTensorPattern matches llama.cpp's --cpu-moe / --n-cpu-moe tensor override.
var expertTensorPattern = regexp.MustCompile(`^ffn_(?:up|down|gate_up|gate)_(?:ch)?exps(?:\.|$)`)

var splitShardPattern = regexp.MustCompile(`(?i)^(.*)-(\d{5})-of-(\d{5})(\.gguf)$`)

// kvTensorNames mark a block that owns an attention KV cache. A fused
// attn_qkv projection only does so outside recurrent blocks: linear-attention
// (gated delta net) blocks use attn_qkv for their recurrent input projection.
var kvTensorNames = map[string]bool{
	"attn_k.weight": true, "attn_kv_a_mqa.weight": true, "attn_k_b.weight": true,
}

const fusedQKVTensorName = "attn_qkv.weight"

var inputTensorNames = map[string]bool{
	"token_embd": true, "per_layer_token_embd": true, "pos_embd": true, "token_types": true, "token_embd_norm": true,
}

type layoutTensor struct {
	name   string
	bytes  int64
	rows   int64 // second dimension (output features) of a matrix
	offset uint64
	known  bool
}

type layoutShard struct {
	scalars     map[string]string
	swaPattern  []bool
	tensors     []layoutTensor
	dataStart   uint64
	fileSize    int64
	tensorCount uint64
	// stamp is taken before the shard is parsed, so a shard replaced while it
	// is being read leaves a stamp that no longer matches and is read again.
	stamp fileStamp
}

// layoutShardParsed runs after each shard's tensor directory is parsed. Tests
// use it to replace a shard mid-read.
var layoutShardParsed = func(string) {}

// ReadLayout reads the tensor layout of a GGUF model. For split models, path is
// the first shard and every sibling shard is read too. Results are cached by the
// path, size and modification time of every shard.
func ReadLayout(path string) (*Layout, error) {
	if layout, ok := layoutCache.get(path); ok {
		return layout, nil
	}
	layout, stamps, err := readLayoutUncached(path)
	if err != nil {
		return nil, err
	}
	layoutCache.put(path, stamps, layout)
	return layout, nil
}

func readLayoutUncached(path string) (*Layout, []fileStamp, error) {
	primary, err := readLayoutShardFile(path)
	if err != nil {
		return nil, nil, layoutError(err)
	}
	paths, err := layoutShardPaths(path, primary.scalars)
	if err != nil {
		return nil, nil, layoutError(err)
	}
	shards := []layoutShard{primary}
	stamps := []fileStamp{primary.stamp}
	for _, shardPath := range paths[1:] {
		shard, err := readLayoutShardFile(shardPath)
		if err != nil {
			return nil, nil, layoutError(fmt.Errorf("%s: %w", filepath.Base(shardPath), err))
		}
		shards = append(shards, shard)
		stamps = append(stamps, shard.stamp)
	}
	if want := exactInt(primary.scalars, "split.tensors.count"); want > 0 {
		var got uint64
		for _, shard := range shards {
			got += shard.tensorCount
		}
		if got != uint64(want) {
			return nil, nil, layoutError(fmt.Errorf("split shards declare %d tensors but contain %d", want, got))
		}
	}
	layout, err := buildLayout(primary, shards)
	if err != nil {
		return nil, nil, layoutError(err)
	}
	return layout, stamps, nil
}

func layoutError(err error) error {
	return fmt.Errorf("GGUF tensor layout unavailable: %w", err)
}

func readLayoutShardFile(path string) (layoutShard, error) {
	f, err := os.Open(path)
	if err != nil {
		return layoutShard{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return layoutShard{}, err
	}
	br := bufio.NewReaderSize(f, metadataReadBufferSize)
	shard, err := readLayoutShard(br)
	if err != nil {
		return layoutShard{}, err
	}
	shard.stamp = fileStamp{path: path, size: info.Size(), modTime: info.ModTime().UnixNano()}
	layoutShardParsed(path)
	pos, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return layoutShard{}, err
	}
	consumed := uint64(pos) - uint64(br.Buffered())
	alignment := uint64(exactInt(shard.scalars, "general.alignment"))
	if alignment == 0 {
		alignment = defaultGGUFAlignment
	}
	shard.dataStart = (consumed + alignment - 1) / alignment * alignment
	shard.fileSize = info.Size()
	if err := resolveTensorSizes(&shard); err != nil {
		return layoutShard{}, err
	}
	return shard, nil
}

func readLayoutShard(r io.Reader) (layoutShard, error) {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return layoutShard{}, err
	}
	if string(magic[:]) != "GGUF" {
		return layoutShard{}, errors.New("invalid magic")
	}
	version, err := readU32(r)
	if err != nil {
		return layoutShard{}, err
	}
	if version < 2 || version > 3 {
		return layoutShard{}, fmt.Errorf("unsupported version %d", version)
	}
	tensorCount, err := readU64(r)
	if err != nil {
		return layoutShard{}, err
	}
	if tensorCount > maxLayoutTensorCount {
		return layoutShard{}, errors.New("unreasonable tensor count")
	}
	metadataCount, err := readU64(r)
	if err != nil {
		return layoutShard{}, err
	}
	if err := checkMetadataCount(metadataCount); err != nil {
		return layoutShard{}, err
	}
	shard := layoutShard{scalars: map[string]string{}, tensorCount: tensorCount}
	meta, budget := boundMetadataReader(r)
	for i := uint64(0); i < metadataCount; i++ {
		key, err := readKey(meta)
		if err != nil {
			return layoutShard{}, err
		}
		if err := budget.retain(key); err != nil {
			return layoutShard{}, err
		}
		typeID, err := readU32(meta)
		if err != nil {
			return layoutShard{}, err
		}
		switch {
		case typeID == 9 && strings.HasSuffix(key, ".attention.sliding_window_pattern"):
			pattern, err := readBoolPattern(meta)
			if err != nil {
				return layoutShard{}, fmt.Errorf("metadata %q: %w", key, err)
			}
			shard.swaPattern = pattern
		case typeID != 9 && layoutMetadataKey(key):
			value, err := readValue(meta, typeID)
			if err != nil {
				return layoutShard{}, fmt.Errorf("metadata %q: %w", key, err)
			}
			shard.scalars[key] = value.display
		default:
			if err := skipSummaryValue(meta, typeID); err != nil {
				return layoutShard{}, fmt.Errorf("metadata %q: %w", key, err)
			}
		}
	}
	shard.tensors = make([]layoutTensor, 0, tensorCount)
	for i := uint64(0); i < tensorCount; i++ {
		tensor, err := readLayoutTensor(r)
		if err != nil {
			return layoutShard{}, err
		}
		shard.tensors = append(shard.tensors, tensor)
	}
	return shard, nil
}

func layoutMetadataKey(key string) bool {
	switch key {
	case "general.architecture", "general.alignment", "split.count", "split.tensors.count":
		return true
	}
	for _, suffix := range []string{
		".block_count", ".attention.sliding_window", ".attention.indexer.key_length",
		".ssm.conv_kernel", ".ssm.inner_size", ".ssm.state_size", ".ssm.group_count",
	} {
		if strings.HasSuffix(key, suffix) {
			return true
		}
	}
	return false
}

// readBoolPattern reads a per-layer boolean array. Integer arrays are accepted
// with non-zero meaning true; arrays of other element types are skipped.
func readBoolPattern(r io.Reader) ([]bool, error) {
	elemType, err := readU32(r)
	if err != nil {
		return nil, err
	}
	count, err := readU64(r)
	if err != nil {
		return nil, err
	}
	size, fixed := fixedSize(elemType)
	if !fixed || elemType == 6 || elemType == 12 || count > maxLayoutPatternLen {
		return nil, skipArrayRemainder(r, elemType, count)
	}
	out := make([]bool, count)
	for i := range out {
		value, err := readUint(r, int(size))
		if err != nil {
			return nil, err
		}
		out[i] = value != 0
	}
	return out, nil
}

func readLayoutTensor(r io.Reader) (layoutTensor, error) {
	nameLength, err := readU64(r)
	if err != nil {
		return layoutTensor{}, err
	}
	if nameLength > maxTensorNameBytes {
		return layoutTensor{}, errors.New("tensor name is unreasonable")
	}
	name := make([]byte, int(nameLength))
	if _, err := io.ReadFull(r, name); err != nil {
		return layoutTensor{}, err
	}
	dimensions, err := readU32(r)
	if err != nil {
		return layoutTensor{}, err
	}
	if dimensions > maxTensorDimensions {
		return layoutTensor{}, errors.New("tensor has unreasonable dimension count")
	}
	elements := uint64(1)
	first, second := uint64(0), uint64(0)
	overflow := false
	for d := uint32(0); d < dimensions; d++ {
		size, err := readU64(r)
		if err != nil {
			return layoutTensor{}, err
		}
		switch d {
		case 0:
			first = size
		case 1:
			second = size
		}
		if size != 0 && elements > math.MaxInt64/size {
			overflow = true
		}
		elements *= size
	}
	typeID, err := readU32(r)
	if err != nil {
		return layoutTensor{}, err
	}
	offset, err := readU64(r)
	if err != nil {
		return layoutTensor{}, err
	}
	tensor := layoutTensor{name: string(name), offset: offset}
	if second <= math.MaxInt64 {
		tensor.rows = int64(second)
	}
	if spec, ok := ggmlTypeSize[typeID]; ok && !overflow && first%uint64(spec[0]) == 0 {
		blocks := elements / uint64(spec[0])
		if blocks <= uint64(math.MaxInt64/spec[1]) {
			tensor.bytes = int64(blocks) * spec[1]
			tensor.known = true
		}
	}
	return tensor, nil
}

// resolveTensorSizes fills sizes of tensors with an unknown ggml type from the
// distance to the next tensor's data offset (or the end of the file).
func resolveTensorSizes(shard *layoutShard) error {
	unknown := false
	for _, tensor := range shard.tensors {
		if !tensor.known {
			unknown = true
			break
		}
	}
	if !unknown {
		return nil
	}
	order := make([]int, len(shard.tensors))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return shard.tensors[order[a]].offset < shard.tensors[order[b]].offset })
	dataBytes := uint64(0)
	if shard.fileSize > 0 && uint64(shard.fileSize) > shard.dataStart {
		dataBytes = uint64(shard.fileSize) - shard.dataStart
	}
	for position, index := range order {
		tensor := &shard.tensors[index]
		if tensor.known {
			continue
		}
		end := dataBytes
		if position+1 < len(order) {
			end = shard.tensors[order[position+1]].offset
		}
		if end < tensor.offset || end > dataBytes {
			return fmt.Errorf("tensor %q has an unknown type and an unresolvable size", tensor.name)
		}
		tensor.bytes = int64(end - tensor.offset)
		tensor.known = true
	}
	return nil
}

func layoutShardPaths(path string, scalars map[string]string) ([]string, error) {
	count := exactInt(scalars, "split.count")
	if count <= 1 {
		return []string{path}, nil
	}
	if count > maxLayoutShards {
		return nil, errors.New("unreasonable split shard count")
	}
	match := splitShardPattern.FindStringSubmatch(filepath.Base(path))
	if match == nil {
		return nil, errors.New("split GGUF is not named -NNNNN-of-NNNNN.gguf")
	}
	if index, _ := strconv.Atoi(match[2]); index != 1 {
		return nil, errors.New("split GGUF path is not the first shard")
	}
	if named, _ := strconv.ParseInt(match[3], 10, 64); named != count {
		return nil, fmt.Errorf("split GGUF name declares %d shards but metadata declares %d", named, count)
	}
	dir := filepath.Dir(path)
	out := make([]string, 0, count)
	for index := int64(1); index <= count; index++ {
		out = append(out, filepath.Join(dir, fmt.Sprintf("%s-%05d-of-%05d%s", match[1], index, count, match[4])))
	}
	return out, nil
}

func buildLayout(primary layoutShard, shards []layoutShard) (*Layout, error) {
	architecture := strings.TrimSpace(primary.scalars["general.architecture"])
	prefix := architecture + "."
	blockCount := exactInt(primary.scalars, prefix+"block_count")
	if blockCount < 0 || blockCount > maxLayoutBlocks {
		return nil, errors.New("unreasonable block count")
	}
	layout := &Layout{Shards: len(shards), Blocks: make([]BlockLayout, blockCount)}
	hasOutput := false
	tokenEmbedding := int64(0)
	for _, shard := range shards {
		for _, tensor := range shard.tensors {
			if tensor.bytes > math.MaxInt64-layout.TensorBytes {
				return nil, errors.New("tensor bytes overflow")
			}
			layout.TensorBytes += tensor.bytes
			if err := layout.classify(tensor, &hasOutput, &tokenEmbedding); err != nil {
				return nil, err
			}
		}
	}
	if !hasOutput {
		layout.OutputBytes += tokenEmbedding
	}
	resolveBlockKV(layout)
	layout.SlidingWindow = exactInt(primary.scalars, prefix+"attention.sliding_window")
	if layout.SlidingWindow > 0 {
		markSlidingWindow(layout, architecture, primary.swaPattern)
	}
	layout.IndexerKeyLength = exactInt(primary.scalars, prefix+"attention.indexer.key_length")
	recurrent, err := recurrentStateBytes(primary.scalars, prefix)
	if err != nil {
		return nil, err
	}
	layout.RecurrentStateBytes = recurrent
	return layout, nil
}

func (l *Layout) classify(tensor layoutTensor, hasOutput *bool, tokenEmbedding *int64) error {
	rest, ok := strings.CutPrefix(tensor.name, "blk.")
	if !ok {
		base, _, _ := strings.Cut(tensor.name, ".")
		switch {
		case tensor.name == "output.weight":
			*hasOutput = true
			l.OutputBytes += tensor.bytes
		case inputTensorNames[base]:
			l.InputBytes += tensor.bytes
			if tensor.name == "token_embd.weight" {
				*tokenEmbedding = tensor.bytes
			}
		default:
			l.OutputBytes += tensor.bytes
		}
		return nil
	}
	indexText, rest, ok := strings.Cut(rest, ".")
	index, err := strconv.Atoi(indexText)
	if !ok || err != nil || index < 0 {
		return fmt.Errorf("tensor %q has an invalid block index", tensor.name)
	}
	if index >= maxLayoutBlocks {
		return errors.New("unreasonable block index")
	}
	for len(l.Blocks) <= index {
		l.Blocks = append(l.Blocks, BlockLayout{})
	}
	block := &l.Blocks[index]
	if expertTensorPattern.MatchString(rest) {
		block.ExpertBytes += tensor.bytes
	} else {
		block.DenseBytes += tensor.bytes
	}
	if kvTensorNames[rest] {
		block.KV = true
	}
	switch rest {
	case fusedQKVTensorName:
		block.fusedQKV = true
	case "attn_k.weight":
		block.KeyWidth = tensor.rows
	case "attn_v.weight":
		block.ValueWidth = tensor.rows
	}
	if strings.HasPrefix(rest, "ssm_") || strings.HasPrefix(rest, "time_mix_") || strings.HasPrefix(rest, "shortconv.") {
		block.Recurrent = true
	}
	return nil
}

func resolveBlockKV(layout *Layout) {
	for i := range layout.Blocks {
		block := &layout.Blocks[i]
		if block.fusedQKV && !block.Recurrent {
			block.KV = true
		}
		block.fusedQKV = false
	}
}

func markSlidingWindow(layout *Layout, architecture string, pattern []bool) {
	if len(pattern) == len(layout.Blocks) {
		for i := range layout.Blocks {
			layout.Blocks[i].SlidingWindow = layout.Blocks[i].KV && pattern[i]
		}
		return
	}
	period, ok := slidingWindowPeriods[architecture]
	if !ok {
		return
	}
	for i := range layout.Blocks {
		layout.Blocks[i].SlidingWindow = layout.Blocks[i].KV && int64(i)%period < period-1
	}
}

// recurrentStateBytes is the per-sequence recurrent state of one layer. Missing
// or out-of-range dimensions mean the model has no recurrent state; dimensions
// whose combined size overflows int64 reject the layout.
func recurrentStateBytes(scalars map[string]string, prefix string) (int64, error) {
	conv := exactInt(scalars, prefix+"ssm.conv_kernel")
	inner := exactInt(scalars, prefix+"ssm.inner_size")
	state := exactInt(scalars, prefix+"ssm.state_size")
	groups := exactInt(scalars, prefix+"ssm.group_count")
	const limit = int64(1) << 24
	if inner <= 0 || state <= 0 || inner > limit || state > limit || conv < 0 || conv > limit || groups < 0 || groups > limit {
		return 0, nil
	}
	checked := checkedInt64{}
	convState := int64(0)
	if conv > 0 {
		convState = checked.mul(conv-1, checked.add(inner, checked.mul(2, checked.mul(groups, state))))
	}
	total := checked.mul(checked.add(convState, checked.mul(state, inner)), recurrentStateElement)
	if checked.overflow {
		return 0, fmt.Errorf("recurrent state size overflows (conv_kernel %d, inner_size %d, state_size %d, group_count %d)", conv, inner, state, groups)
	}
	return total, nil
}

// checkedInt64 multiplies and adds non-negative values, recording overflow
// instead of wrapping.
type checkedInt64 struct{ overflow bool }

func (c *checkedInt64) mul(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		c.overflow = true
		return 0
	}
	return a * b
}

func (c *checkedInt64) add(a, b int64) int64 {
	if a > math.MaxInt64-b {
		c.overflow = true
		return 0
	}
	return a + b
}

type fileStamp struct {
	path    string
	size    int64
	modTime int64
}

type layoutCacheEntry struct {
	stamps []fileStamp
	layout *Layout
}

type layoutCacheStore struct {
	mu      sync.Mutex
	entries map[string]layoutCacheEntry
	order   []string
}

var layoutCache = &layoutCacheStore{entries: map[string]layoutCacheEntry{}}

func (c *layoutCacheStore) get(path string) (*Layout, bool) {
	c.mu.Lock()
	entry, ok := c.entries[path]
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	for _, stamp := range entry.stamps {
		info, err := os.Stat(stamp.path)
		if err != nil || info.Size() != stamp.size || info.ModTime().UnixNano() != stamp.modTime {
			return nil, false
		}
	}
	return entry.layout, true
}

func (c *layoutCacheStore) put(path string, stamps []fileStamp, layout *Layout) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[path]; !exists {
		c.order = append(c.order, path)
	}
	c.entries[path] = layoutCacheEntry{stamps: stamps, layout: layout}
	for len(c.order) > layoutCacheCapacity {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}
