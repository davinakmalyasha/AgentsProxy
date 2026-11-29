package adkrunner

import (
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

func TestUsageMeterAccumulatesAcrossModelCalls(t *testing.T) {
	m := &usageMeter{}
	for _, u := range []*genai.GenerateContentResponseUsageMetadata{
		{PromptTokenCount: 100, CandidatesTokenCount: 20, ThoughtsTokenCount: 5},
		{PromptTokenCount: 80, CandidatesTokenCount: 15, ThoughtsTokenCount: 0},
	} {
		resp := &model.LLMResponse{UsageMetadata: u}
		if _, err := m.afterModel(nil, resp, nil); err != nil {
			t.Fatal(err)
		}
	}
	in, out := m.totals()
	if in != 180 || out != 40 {
		t.Fatalf("usage = %d/%d want 180/40", in, out)
	}
}

func TestUsageMeterIgnoresPartialAndMissingMetadata(t *testing.T) {
	m := &usageMeter{}
	_, _ = m.afterModel(nil, &model.LLMResponse{
		Partial: true, UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount: 999, CandidatesTokenCount: 999,
		},
	}, nil)
	_, _ = m.afterModel(nil, &model.LLMResponse{}, nil)
	in, out := m.totals()
	if in != 0 || out != 0 {
		t.Fatalf("usage = %d/%d want 0/0", in, out)
	}
}
