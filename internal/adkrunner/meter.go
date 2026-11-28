package adkrunner

import (
	"sync"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
)

// usageMeter accumulates provider-reported tokens across every model call in
// one ADK turn. The model-call guard bounds the count; the mutex is defensive
// because ADK does not promise callback serialization.
type usageMeter struct {
	mu  sync.Mutex
	in  int
	out int
}

func (m *usageMeter) afterModel(_ agent.Context, resp *model.LLMResponse, _ error) (*model.LLMResponse, error) {
	if m == nil || resp == nil || resp.Partial || resp.UsageMetadata == nil {
		return resp, nil
	}
	u := resp.UsageMetadata
	in, out := int(u.PromptTokenCount), int(u.CandidatesTokenCount+u.ThoughtsTokenCount)
	if in < 0 {
		in = 0
	}
	if out < 0 {
		out = 0
	}
	m.mu.Lock()
	m.in += in
	m.out += out
	m.mu.Unlock()
	return resp, nil
}

func (m *usageMeter) totals() (in, out int) {
	if m == nil {
		return 0, 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.in, m.out
}

func newUsagePlugin(meter *usageMeter) (*plugin.Plugin, error) {
	return plugin.New(plugin.Config{
		Name:               "usage-meter",
		AfterModelCallback: llmagent.AfterModelCallback(meter.afterModel),
	})
}
