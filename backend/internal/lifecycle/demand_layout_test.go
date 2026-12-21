package lifecycle

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/brantje/llamarack/backend/internal/models"
)

// TestDemandInputUsesTensorLayout checks that launch planning receives the
// GGUF tensor layout, so host-only embeddings and hybrid attention are sized
// from tensors instead of the file size.
func TestDemandInputUsesTensorLayout(t *testing.T) {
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
	path := filepath.Join(dir, "qwen4exp-35b-a3b-q6k-00001-of-00002.gguf")
	s := &Service{}
	model := models.Model{TotalBytes: 54142177760}
	input := s.demandInput(model, path, map[string]string{"ctx-size": "256000"})
	if input.Metadata.Layout == nil || input.Metadata.FullAttentionInterval != 4 || input.Metadata.ExpertUsedCount != 8 {
		t.Fatalf("demand metadata=%+v", input.Metadata)
	}
	demand := s.estimateDemand(model, path, map[string]string{"ctx-size": "256000", "parallel": "1"})
	const gib = int64(1024 * 1024 * 1024)
	if len(demand.GPULayers) != 42 || demand.HostResidentBytes < 20*gib || demand.VRAMBytes() > 40*gib || demand.KVCacheBytes > 7*gib {
		t.Fatalf("layout demand=%d layers host=%d vram=%d kv=%d", len(demand.GPULayers), demand.HostResidentBytes, demand.VRAMBytes(), demand.KVCacheBytes)
	}
}
