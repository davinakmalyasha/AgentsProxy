package api

import (
	"context"
	"fmt"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/internal/llm"
)

func TestProviderMayHaveSpentClassification(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "explicit status", err: fmt.Errorf("%w: status 500", llm.ErrProvider), want: false},
		{name: "post-dispatch decode", err: fmt.Errorf("%w: decode", llm.ErrProvider), want: true},
		{name: "provider text resembling status", err: fmt.Errorf("%w: customer: status 500", llm.ErrProvider), want: true},
		{name: "cancellation", err: context.Canceled, want: true},
		{name: "deadline", err: context.DeadlineExceeded, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := providerMayHaveSpent(tt.err); got != tt.want {
				t.Fatalf("providerMayHaveSpent(%v)=%v want %v", tt.err, got, tt.want)
			}
		})
	}
}
