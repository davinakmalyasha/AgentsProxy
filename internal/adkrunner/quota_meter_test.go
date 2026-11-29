package adkrunner

import (
	"errors"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

func TestQuotaMeterKnownRequiresCompleteMetadataForEveryCall(t *testing.T) {
	m := &usageMeter{}
	for i := 0; i < 2; i++ {
		if _, err := m.beforeModel(nil, nil); err != nil {
			t.Fatal(err)
		}
		_, _ = m.afterModel(nil, &model.LLMResponse{UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount: 10, CandidatesTokenCount: 5,
		}}, nil)
	}
	if !m.known() {
		t.Fatal("two complete calls should have known usage")
	}
	in, out := m.totals()
	if in != 20 || out != 10 {
		t.Fatalf("usage=%d/%d want 20/10", in, out)
	}
}

func TestQuotaMeterMissingPartialAndInterruptedCallsAreUnknown(t *testing.T) {
	tests := map[string]func(*usageMeter){
		"missing metadata": func(m *usageMeter) {
			_, _ = m.beforeModel(nil, nil)
			_, _ = m.afterModel(nil, &model.LLMResponse{}, nil)
		},
		"partial response": func(m *usageMeter) {
			_, _ = m.beforeModel(nil, nil)
			_, _ = m.afterModel(nil, &model.LLMResponse{
				Partial: true, UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 10},
			}, nil)
		},
		"interrupted before response": func(m *usageMeter) {
			_, _ = m.beforeModel(nil, nil)
		},
		"provider error": func(m *usageMeter) {
			_, _ = m.beforeModel(nil, nil)
			_, _ = m.afterModel(nil, nil, errors.New("provider interrupted"))
		},
	}
	for name, act := range tests {
		t.Run(name, func(t *testing.T) {
			m := &usageMeter{}
			act(m)
			if m.known() {
				t.Fatal("unknown provider usage must not authorize finalization/refund")
			}
		})
	}
}
