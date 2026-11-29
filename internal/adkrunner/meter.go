package adkrunner

import (
	"sync"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
)

// usageMeter accumulates provider-reported tokens across every model call in
// one ADK turn. It also tracks whether every dispatched call returned complete
// usage metadata. Missing metadata, partial responses, and provider errors make
// the turn unknown; the runner then retains the conservative reservation.
type usageMeter struct {
	mu       sync.Mutex
	in       int
	out      int
	calls    int
	complete int
	unknown  int
}

func (m *usageMeter) beforeModel(_ agent.Context, _ *model.LLMRequest) (*model.LLMResponse, error) {
	if m != nil {
		m.mu.Lock()
		m.calls++
		m.mu.Unlock()
	}
	return nil, nil
}

func (m *usageMeter) afterModel(_ agent.Context, resp *model.LLMResponse, modelErr error) (*model.LLMResponse, error) {
	if m == nil {
		return resp, nil
	}
	if modelErr != nil || resp == nil || resp.Partial || resp.UsageMetadata == nil {
		m.mu.Lock()
		m.unknown++
		m.mu.Unlock()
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
	m.complete++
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

// known reports whether at least one provider call happened and every call
// produced complete, non-partial usage metadata without a provider error.
func (m *usageMeter) known() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls > 0 && m.unknown == 0 && m.complete == m.calls
}

func newUsagePlugin(meter *usageMeter) (*plugin.Plugin, error) {
	return plugin.New(plugin.Config{
		Name:                "usage-meter",
		BeforeModelCallback: llmagent.BeforeModelCallback(meter.beforeModel),
		AfterModelCallback:  llmagent.AfterModelCallback(meter.afterModel),
	})
}
