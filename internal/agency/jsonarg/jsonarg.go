// Package jsonarg is the single canonical path for jsonb writes on the
// agency plane.
//
// Root cause it fixes: handlers decode request JSON into json.RawMessage and
// stores passed those bytes straight into $n params. Through a direct
// Postgres connection that works; through the Supabase pooler the param
// arrives bytea-typed and every insert fails with
// "invalid input syntax for type json" (SQLSTATE 22P02) — e.g. creating a
// package, project, or article always 500'd in production while working
// locally. Passing validated TEXT works on every path, so that is what
// every jsonb write must do. Invalid input becomes a 422 naming the field
// instead of a 500.
package jsonarg

import (
	"bytes"
	"encoding/json"
)

// InvalidError means the client sent bytes that are not valid JSON for a
// jsonb column. Handlers map it to 422, never 500.
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "invalid JSON for " + e.Field }

// Text validates raw JSON for field and returns it as text for a jsonb
// param. Empty input yields fallback (usually `[]`, `{}`, or `null`).
func Text(field string, raw []byte, fallback string) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return fallback, nil
	}
	if !json.Valid(raw) {
		return "", &InvalidError{Field: field}
	}
	return string(raw), nil
}

// Any marshals a decoded JSON value (e.g. from a PATCH map) for field.
// Nil yields fallback. Marshal output is valid JSON by construction; a
// marshal failure still surfaces as InvalidError, never a driver 500.
func Any(field string, v any, fallback string) (string, error) {
	if v == nil {
		return fallback, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "", &InvalidError{Field: field}
	}
	return string(raw), nil
}
