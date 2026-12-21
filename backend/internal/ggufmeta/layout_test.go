package ggufmeta

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type layoutKV struct {
	key   string
	value any
}

type layoutSpec struct {
	name   string
	dims   []uint64
	typ    uint32
	offset uint64
}

const (
	typeF32  = uint32(0)
	typeF16  = uint32(1)
	typeQ8_0 = uint32(8)
	typeQ6_K = uint32(14)
	typeI8   = uint32(24)
)

// layoutTensors assigns sequential 32-byte-aligned data offsets from type sizes.
func layoutTensors(specs ...layoutSpec) []layoutSpec {
	offset := uint64(0)
	for i := range specs {
		specs[i].offset = offset
		elements := uint64(1)
		for _, dim := range specs[i].dims {
			elements *= dim
		}
		size := ggmlTypeSize[specs[i].typ]
		offset += (elements/uint64(size[0])*uint64(size[1]) + 31) / 32 * 32
	}
	return specs
}

func writeLayoutGGUF(t *testing.T, path string, kvs []layoutKV, tensors []layoutSpec) {
	t.Helper()
	var b bytes.Buffer
	b.WriteString("GGUF")
	layoutWrite(&b, uint32(3))
	layoutWrite(&b, uint64(len(tensors)))
	layoutWrite(&b, uint64(len(kvs)))
	for _, kv := range kvs {
		layoutWriteString(&b, kv.key)
		layoutWriteValue(t, &b, kv.value)
	}
	for _, tensor := range tensors {
		layoutWriteString(&b, tensor.name)
		layoutWrite(&b, uint32(len(tensor.dims)))
		for _, dim := range tensor.dims {
			layoutWrite(&b, dim)
		}
		layoutWrite(&b, tensor.typ)
		layoutWrite(&b, tensor.offset)
	}
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func layoutWriteValue(t *testing.T, b *bytes.Buffer, value any) {
	t.Helper()
	switch v := value.(type) {
	case string:
		layoutWrite(b, uint32(8))
		layoutWriteString(b, v)
	case uint32:
		layoutWrite(b, uint32(4))
		layoutWrite(b, v)
	case int32:
		layoutWrite(b, uint32(5))
		layoutWrite(b, v)
	case uint64:
		layoutWrite(b, uint32(10))
		layoutWrite(b, v)
	case []bool:
		layoutWrite(b, uint32(9))
		layoutWrite(b, uint32(7))
		layoutWrite(b, uint64(len(v)))
		for _, item := range v {
			layoutWrite(b, item)
		}
	case []int32:
		layoutWrite(b, uint32(9))
		layoutWrite(b, uint32(5))
		layoutWrite(b, uint64(len(v)))
		for _, item := range v {
			layoutWrite(b, item)
		}
	case []float32:
		layoutWrite(b, uint32(9))
		layoutWrite(b, uint32(6))
		layoutWrite(b, uint64(len(v)))
		for _, item := range v {
			layoutWrite(b, item)
		}
	case []string:
		layoutWrite(b, uint32(9))
		layoutWrite(b, uint32(8))
		layoutWrite(b, uint64(len(v)))
		for _, item := range v {
			layoutWriteString(b, item)
		}
	default:
		t.Fatalf("unsupported fixture value %T", value)
	}
}

func layoutWriteString(b *bytes.Buffer, value string) {
	layoutWrite(b, uint64(len(value)))
	b.WriteString(value)
}

func layoutWrite(b *bytes.Buffer, value any) {
	_ = binary.Write(b, binary.LittleEndian, value)
}

func readLayoutFresh(t *testing.T, path string) *Layout {
	t.Helper()
	layout, _, err := readLayoutUncached(path)
	if err != nil {
		t.Fatal(err)
	}
	return layout
}

func TestReadLayoutClassifiesTensors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.gguf")
	writeLayoutGGUF(t, path, []layoutKV{
		{"general.architecture", "testarch"},
		{"testarch.block_count", uint32(3)},
		{"tokenizer.ggml.tokens", []string{"a", "b"}},
		{"testarch.rope.dimension_sections", []int32{1, 2}},
	}, layoutTensors(
		layoutSpec{name: "token_embd.weight", dims: []uint64{64, 100}, typ: typeF16},
		layoutSpec{name: "per_layer_token_embd.weight", dims: []uint64{64, 1000}, typ: typeQ8_0},
		layoutSpec{name: "output_norm.weight", dims: []uint64{64}, typ: typeF32},
		layoutSpec{name: "blk.0.attn_q.weight", dims: []uint64{64, 128}, typ: typeF16},
		layoutSpec{name: "blk.0.attn_k.weight", dims: []uint64{64, 32}, typ: typeF16},
		layoutSpec{name: "blk.0.attn_v.weight", dims: []uint64{64, 16}, typ: typeF16},
		layoutSpec{name: "blk.0.ffn_gate_inp.weight", dims: []uint64{64, 8}, typ: typeF32},
		layoutSpec{name: "blk.0.ffn_up_exps.weight", dims: []uint64{256, 64, 8}, typ: typeQ6_K},
		layoutSpec{name: "blk.0.ffn_gate_exps.weight", dims: []uint64{256, 64, 8}, typ: typeQ6_K},
		layoutSpec{name: "blk.0.ffn_down_exps.weight", dims: []uint64{256, 64, 8}, typ: typeQ6_K},
		layoutSpec{name: "blk.1.attn_qkv.weight", dims: []uint64{64, 96}, typ: typeF16},
		layoutSpec{name: "blk.1.attn_qkv_gate.weight", dims: []uint64{64, 96}, typ: typeF16},
		layoutSpec{name: "blk.1.ssm_conv1d.weight", dims: []uint64{4, 64}, typ: typeF32},
		layoutSpec{name: "blk.1.ffn_down_shexp.weight", dims: []uint64{64, 64}, typ: typeF16},
		layoutSpec{name: "blk.2.attn_qkv.weight", dims: []uint64{64, 96}, typ: typeF16},
		layoutSpec{name: "blk.2.ffn_gate_up_exps.weight", dims: []uint64{256, 128, 4}, typ: typeQ8_0},
		layoutSpec{name: "blk.2.ffn_down_chexps.weight", dims: []uint64{256, 64, 4}, typ: typeQ8_0},
	))
	layout := readLayoutFresh(t, path)

	tokenEmbedding := int64(64 * 100 * 2)
	if layout.InputBytes != tokenEmbedding+64*1000/32*34 {
		t.Fatalf("input bytes=%d", layout.InputBytes)
	}
	if layout.OutputBytes != 64*4+tokenEmbedding {
		t.Fatalf("tied output must include a token_embd copy: %d", layout.OutputBytes)
	}
	if len(layout.Blocks) != 3 || layout.Shards != 1 {
		t.Fatalf("blocks=%d shards=%d", len(layout.Blocks), layout.Shards)
	}
	first, recurrent, fused := layout.Blocks[0], layout.Blocks[1], layout.Blocks[2]
	if first.ExpertBytes != 3*(256*64*8/256*210) || first.DenseBytes != 64*128*2+64*32*2+64*16*2+64*8*4 {
		t.Fatalf("block 0=%+v", first)
	}
	if !first.KV || first.Recurrent || first.KeyWidth != 32 || first.ValueWidth != 16 {
		t.Fatalf("block 0 flags=%+v", first)
	}
	if recurrent.KV || !recurrent.Recurrent || recurrent.ExpertBytes != 0 {
		t.Fatalf("a recurrent attn_qkv projection is not a KV cache: %+v", recurrent)
	}
	if !fused.KV || fused.Recurrent || fused.ExpertBytes != (256*128*4+256*64*4)/32*34 || fused.KeyWidth != 0 {
		t.Fatalf("fused qkv block=%+v", fused)
	}
	sum := layout.InputBytes + layout.OutputBytes - tokenEmbedding
	for _, block := range layout.Blocks {
		sum += block.ExpertBytes + block.DenseBytes
	}
	if layout.TensorBytes != sum {
		t.Fatalf("tensor bytes=%d, classified=%d", layout.TensorBytes, sum)
	}
}

func TestReadLayoutUntiedOutputAndGrowingBlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.gguf")
	writeLayoutGGUF(t, path, []layoutKV{{"general.architecture", "testarch"}}, layoutTensors(
		layoutSpec{name: "token_embd.weight", dims: []uint64{64, 10}, typ: typeF32},
		layoutSpec{name: "output.weight", dims: []uint64{64, 10}, typ: typeF16},
		layoutSpec{name: "blk.1.time_mix_key.weight", dims: []uint64{64}, typ: typeF32},
		layoutSpec{name: "blk.1.shortconv.conv.weight", dims: []uint64{64}, typ: typeF32},
	))
	layout := readLayoutFresh(t, path)
	if layout.OutputBytes != 64*10*2 || layout.InputBytes != 64*10*4 {
		t.Fatalf("untied output must not duplicate token_embd: %+v", layout)
	}
	if len(layout.Blocks) != 2 || !layout.Blocks[1].Recurrent || layout.Blocks[0].DenseBytes != 0 {
		t.Fatalf("blocks without block_count metadata must grow from tensor names: %+v", layout.Blocks)
	}
}

func TestReadLayoutSplitShards(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "m-00001-of-00002.gguf")
	second := filepath.Join(dir, "m-00002-of-00002.gguf")
	writeLayoutGGUF(t, first, []layoutKV{
		{"general.architecture", "testarch"}, {"testarch.block_count", uint32(1)},
		{"split.count", uint32(2)}, {"split.tensors.count", int32(2)},
	}, layoutTensors(layoutSpec{name: "blk.0.attn_k.weight", dims: []uint64{64, 64}, typ: typeF16}))
	writeLayoutGGUF(t, second, []layoutKV{{"split.no", uint32(1)}, {"split.count", uint32(2)}},
		layoutTensors(layoutSpec{name: "per_layer_token_embd.weight", dims: []uint64{64, 64}, typ: typeQ8_0}))
	layout := readLayoutFresh(t, first)
	if layout.Shards != 2 || layout.InputBytes != 64*64/32*34 || layout.Blocks[0].DenseBytes != 64*64*2 {
		t.Fatalf("split layout=%+v", layout)
	}

	writeLayoutGGUF(t, first, []layoutKV{
		{"general.architecture", "testarch"}, {"split.count", uint32(2)}, {"split.tensors.count", int32(5)},
	}, layoutTensors(layoutSpec{name: "blk.0.attn_k.weight", dims: []uint64{64, 64}, typ: typeF16}))
	if _, _, err := readLayoutUncached(first); err == nil || !strings.Contains(err.Error(), "declare 5 tensors") {
		t.Fatalf("tensor count mismatch err=%v", err)
	}

	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	writeLayoutGGUF(t, first, []layoutKV{{"split.count", uint32(2)}}, nil)
	if _, _, err := readLayoutUncached(first); err == nil || !strings.Contains(err.Error(), "m-00002-of-00002.gguf") {
		t.Fatalf("missing shard err=%v", err)
	}
}

func TestLayoutShardPaths(t *testing.T) {
	dir := t.TempDir()
	split := func(count uint32) map[string]string {
		return map[string]string{"split.count": itoa(count)}
	}
	if paths, err := layoutShardPaths(filepath.Join(dir, "single.gguf"), map[string]string{}); err != nil || len(paths) != 1 {
		t.Fatalf("single paths=%v err=%v", paths, err)
	}
	paths, err := layoutShardPaths(filepath.Join(dir, "Big-00001-of-00003.GGUF"), split(3))
	if err != nil || len(paths) != 3 || filepath.Base(paths[2]) != "Big-00003-of-00003.GGUF" {
		t.Fatalf("paths=%v err=%v", paths, err)
	}
	for name, test := range map[string]struct {
		path  string
		count uint32
		want  string
	}{
		"unnamed":      {"model.gguf", 2, "not named"},
		"second shard": {"m-00002-of-00002.gguf", 2, "not the first shard"},
		"count":        {"m-00001-of-00003.gguf", 2, "declares 3 shards"},
		"unreasonable": {"m-00001-of-99999.gguf", 99999, "unreasonable"},
	} {
		if _, err := layoutShardPaths(filepath.Join(dir, test.path), split(test.count)); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%s: err=%v", name, err)
		}
	}
}

func itoa(value uint32) string {
	return strconv.FormatUint(uint64(value), 10)
}

func TestReadLayoutSlidingWindow(t *testing.T) {
	dir := t.TempDir()
	attention := func(blocks int) []layoutSpec {
		specs := make([]layoutSpec, 0, blocks)
		for i := 0; i < blocks; i++ {
			specs = append(specs, layoutSpec{name: "blk." + itoa(uint32(i)) + ".attn_k.weight", dims: []uint64{32, 32}, typ: typeF16})
		}
		return layoutTensors(specs...)
	}
	flags := func(layout *Layout) string {
		out := ""
		for _, block := range layout.Blocks {
			if block.SlidingWindow {
				out += "S"
			} else {
				out += "F"
			}
		}
		return out
	}
	for name, test := range map[string]struct {
		kvs  []layoutKV
		want string
	}{
		"bool pattern": {[]layoutKV{{"general.architecture", "custom"}, {"custom.block_count", uint32(4)}, {"custom.attention.sliding_window", uint32(128)}, {"custom.attention.sliding_window_pattern", []bool{true, false, true, true}}}, "SFSS"},
		"int pattern":  {[]layoutKV{{"general.architecture", "custom"}, {"custom.block_count", uint32(4)}, {"custom.attention.sliding_window", uint32(128)}, {"custom.attention.sliding_window_pattern", []int32{0, 1, 0, 1}}}, "FSFS"},
		"arch period":  {[]layoutKV{{"general.architecture", "gemma3"}, {"gemma3.block_count", uint32(7)}, {"gemma3.attention.sliding_window", uint32(512)}}, "SSSSSFS"},
		"bad length":   {[]layoutKV{{"general.architecture", "gpt-oss"}, {"gpt-oss.block_count", uint32(4)}, {"gpt-oss.attention.sliding_window", uint32(128)}, {"gpt-oss.attention.sliding_window_pattern", []bool{true}}}, "SFSF"},
		"float array":  {[]layoutKV{{"general.architecture", "custom"}, {"custom.block_count", uint32(2)}, {"custom.attention.sliding_window", uint32(128)}, {"custom.attention.sliding_window_pattern", []float32{1, 1}}}, "FF"},
		"no window":    {[]layoutKV{{"general.architecture", "gemma3"}, {"gemma3.block_count", uint32(2)}}, "FF"},
		"scalar":       {[]layoutKV{{"general.architecture", "custom"}, {"custom.block_count", uint32(2)}, {"custom.attention.sliding_window", uint32(128)}, {"custom.attention.sliding_window_pattern", uint32(1)}}, "FF"},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".gguf")
		blocks := int(exactInt(map[string]string{"n": scalarOf(test.kvs)}, "n"))
		writeLayoutGGUF(t, path, test.kvs, attention(blocks))
		layout := readLayoutFresh(t, path)
		if got := flags(layout); got != test.want {
			t.Fatalf("%s: sliding window flags=%s want %s", name, got, test.want)
		}
	}
}

func scalarOf(kvs []layoutKV) string {
	for _, kv := range kvs {
		if strings.HasSuffix(kv.key, ".block_count") {
			return itoa(kv.value.(uint32))
		}
	}
	return "0"
}

func TestReadBoolPatternSkipsLargeArrays(t *testing.T) {
	var b bytes.Buffer
	layoutWrite(&b, uint32(7))
	layoutWrite(&b, maxLayoutPatternLen+1)
	b.Write(make([]byte, int(maxLayoutPatternLen+1)))
	b.WriteString("tail")
	reader := bytes.NewReader(b.Bytes())
	pattern, err := readBoolPattern(reader)
	if err != nil || pattern != nil {
		t.Fatalf("large pattern=%v err=%v", pattern, err)
	}
	if rest, _ := io.ReadAll(reader); string(rest) != "tail" {
		t.Fatalf("large pattern was not skipped exactly: %q", rest)
	}
	for _, input := range [][]byte{{}, {7, 0, 0, 0}, {7, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 1}} {
		if _, err := readBoolPattern(bytes.NewReader(input)); err == nil {
			t.Fatalf("truncated pattern %v must fail", input)
		}
	}
}

func TestReadLayoutRecurrentStateAndIndexer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.gguf")
	writeLayoutGGUF(t, path, []layoutKV{
		{"general.architecture", "hybrid"}, {"hybrid.block_count", uint32(1)},
		{"hybrid.ssm.conv_kernel", uint32(4)}, {"hybrid.ssm.inner_size", uint32(4096)},
		{"hybrid.ssm.state_size", uint32(128)}, {"hybrid.ssm.group_count", uint32(16)},
		{"hybrid.attention.indexer.key_length", uint32(128)},
	}, layoutTensors(layoutSpec{name: "blk.0.ssm_a", dims: []uint64{32}, typ: typeF32}))
	layout := readLayoutFresh(t, path)
	if want := int64((3*(4096+2*16*128) + 128*4096) * 4); layout.RecurrentStateBytes != want {
		t.Fatalf("recurrent state=%d want %d", layout.RecurrentStateBytes, want)
	}
	if layout.IndexerKeyLength != 128 {
		t.Fatalf("indexer key length=%d", layout.IndexerKeyLength)
	}
	scalars := map[string]string{"m.ssm.inner_size": "64", "m.ssm.state_size": "16"}
	if got, err := recurrentStateBytes(scalars, "m."); err != nil || got != 16*64*4 {
		t.Fatalf("state without conv kernel=%d err=%v", got, err)
	}
	for _, invalid := range []map[string]string{
		{},
		{"m.ssm.inner_size": "64"},
		{"m.ssm.inner_size": "64", "m.ssm.state_size": "16", "m.ssm.conv_kernel": "-1"},
		{"m.ssm.inner_size": "999999999", "m.ssm.state_size": "16"},
	} {
		if got, err := recurrentStateBytes(invalid, "m."); err != nil || got != 0 {
			t.Fatalf("invalid ssm metadata %v gave %d err=%v", invalid, got, err)
		}
	}
}

// TestReadLayoutRejectsOverflowingRecurrentState uses dimensions that each pass
// the per-dimension limit but whose combined state size overflows int64, which
// used to wrap to a negative cache size.
func TestReadLayoutRejectsOverflowingRecurrentState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.gguf")
	limit := uint32(1 << 24)
	writeLayoutGGUF(t, path, []layoutKV{
		{"general.architecture", "hybrid"}, {"hybrid.block_count", uint32(1)},
		{"hybrid.ssm.conv_kernel", limit}, {"hybrid.ssm.inner_size", limit},
		{"hybrid.ssm.state_size", limit}, {"hybrid.ssm.group_count", limit},
	}, layoutTensors(layoutSpec{name: "blk.0.ssm_a", dims: []uint64{32}, typ: typeF32}))
	if layout, err := ReadLayout(path); err == nil || !strings.Contains(err.Error(), "recurrent state size overflows") {
		t.Fatalf("overflowing recurrent state must reject the layout: %+v err=%v", layout, err)
	}
	checked := checkedInt64{}
	if got := checked.add(math.MaxInt64, 0); got != math.MaxInt64 || checked.overflow {
		t.Fatalf("add without overflow=%d overflow=%v", got, checked.overflow)
	}
	if checked.add(math.MaxInt64, 1); !checked.overflow {
		t.Fatal("add must report overflow")
	}
}

func TestReadLayoutUnknownTensorTypeUsesOffsets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.gguf")
	tensors := []layoutSpec{
		{name: "blk.0.attn_k.weight", dims: []uint64{64, 64}, typ: 99, offset: 0},
		{name: "blk.0.ffn_up_exps.weight", dims: []uint64{64, 64, 2}, typ: typeF16, offset: 4096},
		{name: "blk.0.ffn_down_exps.weight", dims: []uint64{64, 64, 2}, typ: 99, offset: 4096 + 16384},
	}
	writeLayoutGGUF(t, path, []layoutKV{{"general.architecture", "testarch"}, {"general.alignment", uint32(64)}}, tensors)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	dataStart := (info.Size() + 63) / 64 * 64
	if err := os.Truncate(path, dataStart+4096+16384+1000); err != nil {
		t.Fatal(err)
	}
	layout := readLayoutFresh(t, path)
	if block := layout.Blocks[0]; block.DenseBytes != 4096 || block.ExpertBytes != 16384+1000 {
		t.Fatalf("offset-derived sizes=%+v", block)
	}

	if err := os.Truncate(path, dataStart+100); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readLayoutUncached(path); err == nil || !strings.Contains(err.Error(), "unresolvable size") {
		t.Fatalf("unresolvable size err=%v", err)
	}
}

func TestReadLayoutCachesUntilFilesChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.gguf")
	write := func(blocks uint32) {
		writeLayoutGGUF(t, path, []layoutKV{{"general.architecture", "testarch"}, {"testarch.block_count", blocks}},
			layoutTensors(layoutSpec{name: "blk.0.attn_k.weight", dims: []uint64{32, 32}, typ: typeF16}))
	}
	write(1)
	first, err := ReadLayout(path)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := ReadLayout(path); err != nil || again != first {
		t.Fatalf("unchanged files must hit the cache: %p %p err=%v", again, first, err)
	}
	write(2)
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	changed, err := ReadLayout(path)
	if err != nil || changed == first || len(changed.Blocks) != 2 {
		t.Fatalf("changed files must be re-read: %+v err=%v", changed, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLayout(path); err == nil {
		t.Fatal("a removed file must not be served from the cache")
	}
}

// TestReadLayoutDoesNotCacheShardReplacedWhileReading replaces the shard after
// its tensor directory is parsed. The cache entry must keep the stamp of the
// file that was read, so the next call reads the replacement.
func TestReadLayoutDoesNotCacheShardReplacedWhileReading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.gguf")
	write := func(blocks uint32) {
		writeLayoutGGUF(t, path, []layoutKV{{"general.architecture", "testarch"}, {"testarch.block_count", blocks}},
			layoutTensors(layoutSpec{name: "blk.0.attn_k.weight", dims: []uint64{32, 32}, typ: typeF16}))
	}
	write(1)
	replaced := false
	layoutShardParsed = func(string) {
		if !replaced {
			replaced = true
			write(2)
			later := time.Now().Add(time.Minute)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() { layoutShardParsed = func(string) {} })
	first, err := ReadLayout(path)
	if err != nil || len(first.Blocks) != 1 {
		t.Fatalf("first read=%+v err=%v", first, err)
	}
	second, err := ReadLayout(path)
	if err != nil || len(second.Blocks) != 2 {
		t.Fatalf("a shard replaced during the read must be read again: %+v err=%v", second, err)
	}
}

func TestLayoutCacheEvictsOldestEntries(t *testing.T) {
	cache := &layoutCacheStore{entries: map[string]layoutCacheEntry{}}
	layout := &Layout{}
	for i := 0; i < layoutCacheCapacity+2; i++ {
		cache.put("model-"+itoa(uint32(i)), nil, layout)
	}
	cache.put("model-5", nil, layout)
	if len(cache.entries) != layoutCacheCapacity || len(cache.order) != layoutCacheCapacity {
		t.Fatalf("entries=%d order=%d", len(cache.entries), len(cache.order))
	}
	if _, ok := cache.get("model-0"); ok {
		t.Fatal("oldest entry must be evicted")
	}
	if got, ok := cache.get("model-5"); !ok || got != layout {
		t.Fatal("recent entry must stay cached")
	}
}

func TestReadLayoutRejectsMalformedFiles(t *testing.T) {
	dir := t.TempDir()
	header := func(version uint32, tensors, metadata uint64) []byte {
		var b bytes.Buffer
		b.WriteString("GGUF")
		layoutWrite(&b, version)
		layoutWrite(&b, tensors)
		layoutWrite(&b, metadata)
		return b.Bytes()
	}
	tensor := func(name string, dims []uint64, extra ...any) []byte {
		var b bytes.Buffer
		layoutWriteString(&b, name)
		layoutWrite(&b, uint32(len(dims)))
		for _, dim := range dims {
			layoutWrite(&b, dim)
		}
		for _, value := range extra {
			layoutWrite(&b, value)
		}
		return b.Bytes()
	}
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	var badKV bytes.Buffer
	layoutWriteString(&badKV, "general.architecture")
	layoutWrite(&badKV, uint32(99))
	var badPattern bytes.Buffer
	layoutWriteString(&badPattern, "m.attention.sliding_window_pattern")
	layoutWrite(&badPattern, uint32(9))
	var badSkip bytes.Buffer
	layoutWriteString(&badSkip, "other.key")
	layoutWrite(&badSkip, uint32(99))
	var longName bytes.Buffer
	layoutWrite(&longName, maxTensorNameBytes+1)

	cases := map[string][]byte{
		"empty":           {},
		"magic":           []byte("NOPE"),
		"version":         header(9, 0, 0),
		"no version":      []byte("GGUF"),
		"no tensor count": append([]byte("GGUF"), 3, 0, 0, 0),
		"tensor count":    header(3, maxLayoutTensorCount+1, 0),
		"no kv count":     header(3, 0, 0)[:16],
		"kv count":        header(3, 0, maxMetadataCount+1),
		"no key":          header(3, 0, 1),
		"no type":         join(header(3, 0, 1), []byte{4, 0, 0, 0, 0, 0, 0, 0}, []byte("abcd")),
		"bad scalar":      join(header(3, 0, 1), badKV.Bytes()),
		"bad pattern":     join(header(3, 0, 1), badPattern.Bytes()),
		"bad skip":        join(header(3, 0, 1), badSkip.Bytes()),
		"no tensor":       header(3, 1, 0),
		"long name":       join(header(3, 1, 0), longName.Bytes()),
		"short name":      join(header(3, 1, 0), []byte{5, 0, 0, 0, 0, 0, 0, 0, 'a'}),
		"no dims":         join(header(3, 1, 0), tensor("a", nil)[:9]),
		"many dims":       join(header(3, 1, 0), tensor("a", make([]uint64, 9))),
		"short dims":      join(header(3, 1, 0), tensor("a", []uint64{1, 2})[:20]),
		"no type id":      join(header(3, 1, 0), tensor("a", []uint64{1})),
		"no offset":       join(header(3, 1, 0), tensor("a", []uint64{1}, uint32(0))),
		"block index":     join(header(3, 1, 0), tensor("blk.x.attn_k.weight", []uint64{32}, uint32(0), uint64(0))),
		"block no dot":    join(header(3, 1, 0), tensor("blk.7", []uint64{32}, uint32(0), uint64(0))),
		"block too big":   join(header(3, 1, 0), tensor("blk.99999.attn_k.weight", []uint64{32}, uint32(0), uint64(0))),
	}
	for name, data := range cases {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".gguf")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadLayout(path); err == nil || !strings.Contains(err.Error(), "GGUF tensor layout unavailable") {
			t.Fatalf("%s: err=%v", name, err)
		}
	}
	if _, err := ReadLayout(filepath.Join(dir, "missing.gguf")); err == nil {
		t.Fatal("missing file must fail")
	}

	path := filepath.Join(dir, "blocks.gguf")
	writeLayoutGGUF(t, path, []layoutKV{{"general.architecture", "m"}, {"m.block_count", uint32(maxLayoutBlocks + 1)}}, nil)
	if _, err := ReadLayout(path); err == nil || !strings.Contains(err.Error(), "block count") {
		t.Fatalf("block count err=%v", err)
	}
	huge := make([]layoutSpec, 0, 5)
	for i := 0; i < 5; i++ {
		huge = append(huge, layoutSpec{name: "t" + itoa(uint32(i)), dims: []uint64{1 << 62}, typ: typeI8, offset: uint64(i)})
	}
	writeLayoutGGUF(t, path, nil, huge)
	if _, err := ReadLayout(path); err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Fatalf("tensor byte overflow err=%v", err)
	}
}

func TestReadLayoutTensorSizeEdgeCases(t *testing.T) {
	read := func(dims []uint64, typ uint32) layoutTensor {
		t.Helper()
		var b bytes.Buffer
		layoutWriteString(&b, "t")
		layoutWrite(&b, uint32(len(dims)))
		for _, dim := range dims {
			layoutWrite(&b, dim)
		}
		layoutWrite(&b, typ)
		layoutWrite(&b, uint64(64))
		tensor, err := readLayoutTensor(&b)
		if err != nil {
			t.Fatal(err)
		}
		return tensor
	}
	if tensor := read([]uint64{256, 3}, typeQ6_K); !tensor.known || tensor.bytes != 3*210 || tensor.rows != 3 || tensor.offset != 64 {
		t.Fatalf("q6_k tensor=%+v", tensor)
	}
	if tensor := read([]uint64{100}, typeQ6_K); tensor.known {
		t.Fatalf("a row that is not a whole number of blocks has no type size: %+v", tensor)
	}
	if tensor := read([]uint64{1 << 40, 1 << 40}, typeF32); tensor.known {
		t.Fatalf("element overflow must leave the size unknown: %+v", tensor)
	}
	if tensor := read([]uint64{1 << 61}, typeF32); tensor.known {
		t.Fatalf("byte overflow must leave the size unknown: %+v", tensor)
	}
	if tensor := read([]uint64{32}, 99); tensor.known || tensor.bytes != 0 {
		t.Fatalf("unknown type=%+v", tensor)
	}
}

// TestReadLayoutQwen4ExpFixture reads the header-only copy of a real split
// Qwen4-35B-A3B Q6_K GGUF: real tensor names, shapes and types, no payload.
// llama.cpp's fit-params reported 21267 MiB of host-only model memory for it.
func TestReadLayoutQwen4ExpFixture(t *testing.T) {
	path := extractQwen4ExpFixture(t, t.TempDir())
	layout, err := ReadLayout(path)
	if err != nil {
		t.Fatal(err)
	}
	const mib = int64(1 << 20)
	kv, recurrent := 0, 0
	var experts, dense int64
	for _, block := range layout.Blocks {
		experts += block.ExpertBytes
		dense += block.DenseBytes
		if block.KV {
			kv++
			if block.KeyWidth != 512 || block.ValueWidth != 512 {
				t.Fatalf("attention widths=%+v", block)
			}
		}
		if block.Recurrent {
			recurrent++
		}
	}
	if layout.Shards != 2 || len(layout.Blocks) != 41 || kv != 11 || recurrent != 30 {
		t.Fatalf("shards=%d blocks=%d kv=%d recurrent=%d", layout.Shards, len(layout.Blocks), kv, recurrent)
	}
	if layout.InputBytes/mib != 21267 || experts/mib != 27876 || dense/mib != 1960 || layout.OutputBytes/mib != 519 {
		t.Fatalf("input=%dMiB experts=%dMiB dense=%dMiB output=%dMiB", layout.InputBytes/mib, experts/mib, dense/mib, layout.OutputBytes/mib)
	}
	if layout.IndexerKeyLength != 128 || layout.RecurrentStateBytes != 2195456 || layout.SlidingWindow != 0 {
		t.Fatalf("attention metadata=%+v", layout)
	}
}

// extractQwen4ExpFixture writes the Qwen4 layout fixture shards into dir and
// returns the first shard's path.
func extractQwen4ExpFixture(t *testing.T, dir string) string {
	t.Helper()
	for index := 1; index <= 2; index++ {
		name := "qwen4exp-35b-a3b-q6k-0000" + itoa(uint32(index)) + "-of-00002.gguf"
		compressed, err := os.Open(filepath.Join("testdata", name+".gz"))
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

func TestDeriveHybridAttentionMetadata(t *testing.T) {
	derived := derive(map[string]string{
		"general.architecture": "qwen35", "qwen35.full_attention_interval": "4", "qwen35.nextn_predict_layers": "1",
	})
	if derived.FullAttentionInterval != 4 || derived.NextNPredictLayers != 1 {
		t.Fatalf("derived=%+v", derived)
	}
	if !summaryMetadataKey("qwen35.full_attention_interval") {
		t.Fatal("summary reads full_attention_interval")
	}
}
