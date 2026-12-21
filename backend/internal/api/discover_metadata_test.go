package api

import (
	"testing"

	"github.com/brantje/llamarack/backend/internal/ggufmeta"
)

func TestRecommendationMetadataKeepsHybridAttention(t *testing.T) {
	metadata := recommendationMetadata(ggufmeta.Derived{Architecture: "qwen35", BlockCount: 41, ExpertUsedCount: 8, FullAttentionInterval: 4, NextNPredictLayers: 1})
	if metadata.FullAttentionInterval != 4 || metadata.NextNLayers != 1 || metadata.ExpertUsedCount != 8 || metadata.BlockCount != 41 {
		t.Fatalf("metadata=%+v", metadata)
	}
}
