package jsonarg

import "testing"

func TestText(t *testing.T) {
	if got, err := Text("features", []byte(`["a"]`), `[]`); err != nil || got != `["a"]` {
		t.Errorf("valid: got %q err %v", got, err)
	}
	if got, err := Text("features", nil, `[]`); err != nil || got != `[]` {
		t.Errorf("empty: got %q err %v", got, err)
	}
	if _, err := Text("features", []byte(`plain string`), `[]`); err == nil {
		t.Error("invalid JSON should fail with InvalidError")
	} else if _, ok := err.(*InvalidError); !ok {
		t.Errorf("wrong error type %T", err)
	}
}

func TestAny(t *testing.T) {
	if got, err := Any("tags", []any{"a", "b"}, `null`); err != nil || got != `["a","b"]` {
		t.Errorf("slice: got %q err %v", got, err)
	}
	if got, err := Any("tags", nil, `null`); err != nil || got != `null` {
		t.Errorf("nil: got %q err %v", got, err)
	}
	if got, err := Any("tags", "abc", `null`); err != nil || got != `"abc"` {
		t.Errorf("string: got %q err %v (stored as JSON string, never a 500)", got, err)
	}
}
