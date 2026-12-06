// Runtime argument validation.
//
// The tools advertised JSON Schemas to the provider but never checked the
// model's arguments against them. Run unmarshals into a struct, which is a
// no-op for a wrong-typed field, so bad arguments silently ran the tool
// with zero values and reported success.
package agentstools

import (
	"encoding/json"
	"strings"
	"testing"
)

func mustRaw(t *testing.T, s string) json.RawMessage {
	t.Helper()
	b := json.RawMessage(s)
	if !json.Valid(b) {
		t.Fatalf("test fixture is not valid JSON: %s", s)
	}
	return b
}

const dateSchema = `{"type":"object","properties":{"from":{"type":"string","format":"date"}}}`
const limitSchema = `{"type":"object","properties":{"limit":{"type":"integer","minimum":1}}}`
const enumSchema = `{"type":"object","properties":{"type":{"type":"string","enum":["lapangan","kantin","semua"]}}}`

func TestValidateAcceptsWhatTheSchemaAllows(t *testing.T) {
	cases := []struct {
		schema, args string
	}{
		{dateSchema, `{"from":"2026-10-01"}`},
		{dateSchema, `{}`}, // every property is optional today
		{limitSchema, `{"limit":5}`},
		{limitSchema, `{"limit":"7"}`}, // numeric string: tolerated on purpose
		{enumSchema, `{"type":"semua"}`},
		{dateSchema, `{"from":"2026-10-01","extra":"ignored"}`}, // extras tolerated
		{dateSchema, `null`},
	}
	for i, c := range cases {
		if err := ValidateArgs(mustRaw(t, c.schema), mustRaw(t, c.args)); err != nil {
			t.Errorf("case %d: unexpected error: %v", i, err)
		}
	}
}

func TestValidateRejectsMalformedDates(t *testing.T) {
	// The reason this matters: the tools do time.Parse on these and fall
	// back to "this month" when it fails, so a bad date used to become a
	// confident answer about the wrong period rather than an error.
	for _, bad := range []string{`"15-10-2026"`, `"2026-13-01"`, `"2026-02-30"`, `"oktober"`, `""`, `20261001`} {
		args := `{"from":` + bad + `}`
		if err := ValidateArgs(mustRaw(t, dateSchema), mustRaw(t, args)); err == nil {
			t.Errorf("date %s should have been rejected", bad)
		}
	}
}

func TestValidateAcceptsRealLeapDay(t *testing.T) {
	// Guards against a validator that only checks the shape.
	if err := ValidateArgs(mustRaw(t, dateSchema), mustRaw(t, `{"from":"2028-02-29"}`)); err != nil {
		t.Errorf("2028 is a leap year, should be accepted: %v", err)
	}
}

func TestValidateRejectsWrongTypes(t *testing.T) {
	// The bug this replaces: {"limit":"abc"} reached Run, Left Limit at 0,
	// and the tool used its default while reporting success.
	if err := ValidateArgs(mustRaw(t, limitSchema), mustRaw(t, `{"limit":"abc"}`)); err == nil {
		t.Error("a non-numeric limit should be rejected")
	}
	// A fractional value where a whole number is declared.
	if err := ValidateArgs(mustRaw(t, limitSchema), mustRaw(t, `{"limit":1.5}`)); err == nil {
		t.Error("a fractional limit should be rejected")
	}
	// An object where a string is declared.
	if err := ValidateArgs(mustRaw(t, dateSchema), mustRaw(t, `{"from":{"y":2026}}`)); err == nil {
		t.Error("an object where a date string is declared should be rejected")
	}
}

func TestValidateEnforcesMinimum(t *testing.T) {
	if err := ValidateArgs(mustRaw(t, limitSchema), mustRaw(t, `{"limit":0}`)); err == nil {
		t.Error("limit 0 violates minimum 1 and should be rejected")
	}
}

func TestValidateEnforcesEnum(t *testing.T) {
	err := ValidateArgs(mustRaw(t, enumSchema), mustRaw(t, `{"type":"sewa"}`))
	if err == nil {
		t.Fatal("a value outside the enum should be rejected")
	}
	// The message has to name the allowed values, or the model cannot
	// correct itself on the retry round.
	if !strings.Contains(err.Error(), "lapangan") || !strings.Contains(err.Error(), "kantin") {
		t.Errorf("enum error should list the allowed values, got %q", err)
	}
}

func TestValidateEnforcesRequired(t *testing.T) {
	schema := `{"type":"object","required":["booking_id"],"properties":{"booking_id":{"type":"string"}}}`
	if err := ValidateArgs(mustRaw(t, schema), mustRaw(t, `{}`)); err == nil {
		t.Error("a missing required argument should be rejected")
	}
	if err := ValidateArgs(mustRaw(t, schema), mustRaw(t, `{"booking_id":"x"}`)); err != nil {
		t.Errorf("present required argument should pass: %v", err)
	}
}

func TestValidateRejectsNonObjectArguments(t *testing.T) {
	for _, bad := range []string{`[]`, `"text"`, `42`, `true`} {
		if err := ValidateArgs(mustRaw(t, dateSchema), mustRaw(t, bad)); err == nil {
			t.Errorf("arguments %s should be rejected", bad)
		}
	}
}

func TestValidateToleratesMissingOrBrokenSchema(t *testing.T) {
	// A schema we cannot parse is our bug, not the caller's. Blocking a
	// working tool over it would turn a typo in meta.go into an outage.
	if err := ValidateArgs(nil, mustRaw(t, `{"limit":0}`)); err != nil {
		t.Errorf("nil schema should skip validation, got %v", err)
	}
	// Deliberately not valid JSON, so it bypasses mustRaw.
	if err := ValidateArgs(json.RawMessage(`not json`), mustRaw(t, `{"limit":0}`)); err != nil {
		t.Errorf("unparseable schema should skip validation, got %v", err)
	}
}

// Every real tool's schema must survive the validator's own parser. A
// schema written in a shape the validator mishandles would either reject
// every call or, worse, silently accept anything.
// A schema property the tool body never reads is a silent failure: the
// model fills it in correctly, the handler ignores it, and the call fails
// for a reason that has nothing to do with what the model sent.
//
// book_slot had exactly this: the schema declared `court`, the body read
// `facility_id`, so every booking attempt from chat sent no usable id and
// came back "unknown facility". The model was doing its job correctly.
func TestSchemaPropertiesAreAllReadByTheTool(t *testing.T) {
	ts := NewToolSetFor(nil, "centrum", "owner")
	// Declared property -> the json tag the body unmarshals.
	bodyTags := map[string][]string{
		"book_slot": {
			"facility_id", "facility_name", "date", "start_time", "end_time", "customer_name", "customer_phone",
			"notes", "deposit", "idempotency_key",
		},
		"cancel_booking":         {"booking_id", "note"},
		"list_bookings":          {"date", "status", "facility_id"},
		"get_pricing":            {},
		"check_stock":            {"name", "low_only"},
		"adjust_stock":           {"product_id", "product_name", "delta", "count", "reason", "note"},
		"search_member":          {"name", "phone"},
		"search_customer":        {"name", "phone"},
		"find_bookings":          {"customer_name", "phone", "from", "to", "status", "limit"},
		"list_blocks":            {"date", "facility_id"},
		"list_series":            {"status"},
		"create_series":          {"facility_name", "facility_id", "customer_name", "customer_phone", "weekday", "start_time", "end_time", "start_date", "end_date"},
		"manage_series":          {"series_id", "action", "end_date"},
		"reschedule_booking":     {"booking_id", "new_date", "new_start_time", "new_end_time", "facility_name", "facility_id"},
		"register_member":        {"name", "phone", "balance"},
		"register_customer":      {"name", "phone", "notes"},
		"update_customer_notes":  {"customer_id", "phone", "notes"},
		"create_kantin_product":  {"name", "category", "price", "cost_price", "track_stock", "stock", "low_stock_threshold"},
		"void_kantin_sale":       {"sale_id"},
		"block_court":            {"facility_name", "facility_id", "block_date", "start_time", "end_time", "reason"},
		"unblock_court":          {"block_id"},
		"record_booking_payment": {"booking_id", "amount", "method", "note", "idempotency_key"},
		"set_booking_status":     {"booking_id", "status"},
		"create_expense":         {"category", "amount", "note", "spent_at"},
		"list_expenses":          {"from", "to", "category"},
		"record_kantin_sale":     {"items", "method", "customer_name", "note", "booking_id", "idempotency_key"},
		"update_kantin_product":  {"product_id", "product_name", "name", "category", "price", "cost_price", "track_stock", "low_stock_threshold", "is_active"},
		"delete_kantin_product":  {"product_id", "product_name"},
		"list_booking_payments":  {"booking_id", "from", "to", "limit"},
		"delete_payment":         {"payment_id"},
		"update_payment":         {"payment_id", "amount", "method", "note"},
		"update_expense":         {"expense_id", "category", "amount", "note", "spent_at"},
		"delete_expense":         {"expense_id"},
		"update_block":           {"block_id", "block_date", "start_time", "end_time", "reason"},
	}
	for tool, tags := range bodyTags {
		toolDef, ok := ts.Get(tool)
		if !ok {
			continue
		}
		var s struct {
			Properties map[string]map[string]any `json:"properties"`
			Required   []string                  `json:"required"`
		}
		if err := json.Unmarshal(toolDef.Parameters, &s); err != nil {
			t.Errorf("%s: parameters unparseable: %v", tool, err)
			continue
		}
		for prop := range s.Properties {
			found := false
			for _, tag := range tags {
				if prop == tag {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: schema declares %q but the tool body reads none of %v",
					tool, prop, tags)
			}
		}
		// A required argument the body ignores is the same defect wearing
		// a different hat.
		for _, req := range s.Required {
			found := false
			for _, tag := range tags {
				if req == tag {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: requires %q but the tool body reads none of %v",
					tool, req, tags)
			}
		}
	}
}

// book_slot must require the arguments it cannot work without. Without
// this the model could omit facility_id and get "unknown facility" back,
// which reads like a data problem rather than a malformed call.
func TestBookSlotRequiresItsIdentifyingArguments(t *testing.T) {
	ts := NewToolSetFor(nil, "centrum", "owner")
	tool, ok := ts.Get("book_slot")
	if !ok {
		t.Skip("book_slot not in the owner toolset")
	}
	var s struct {
		Properties map[string]map[string]any `json:"properties"`
		Required   []string                  `json:"required"`
	}
	if err := json.Unmarshal(tool.Parameters, &s); err != nil {
		t.Fatal(err)
	}
	// The court may be identified by id OR by name (resolved
	// server-side) — neither alone is required, so the schema declares
	// both properties but requires only the booking's own fields.
	for _, want := range []string{"facility_id", "facility_name", "date", "start_time", "end_time", "customer_name"} {
		inSchema := false
		for p := range s.Properties {
			if p == want {
				inSchema = true
			}
		}
		if !inSchema {
			t.Errorf("book_slot schema is missing property %q", want)
		}
	}
	for _, want := range []string{"date", "start_time", "end_time", "customer_name"} {
		required := false
		for _, r := range s.Required {
			if r == want {
				required = true
			}
		}
		if !required {
			t.Errorf("book_slot must require %q", want)
		}
	}
	for _, notRequired := range []string{"facility_id", "facility_name"} {
		for _, r := range s.Required {
			if r == notRequired {
				t.Errorf("book_slot must not require %q (either identifier is accepted)", notRequired)
			}
		}
	}
	// And the arguments must validate, so a malformed call is rejected
	// before the INSERT rather than committing an empty facility_id.
	if err := ValidateArgs(tool.Parameters, mustRaw(t, `{"facility_id":"f1"}`)); err == nil {
		t.Error("a call missing date/times/name should be rejected")
	}
	if err := ValidateArgs(tool.Parameters, mustRaw(t,
		`{"facility_id":"f1","date":"2026-09-10","start_time":"19:00","end_time":"20:00","customer_name":"Alice"}`)); err != nil {
		t.Errorf("a complete call should validate: %v", err)
	}
}

func TestEveryRegistrySchemaIsValidJSONObject(t *testing.T) {
	ts := NewToolSetFor(nil, "centrum", "owner")
	for _, name := range ts.Names() {
		tool, ok := ts.Get(name)
		if !ok {
			t.Fatalf("Names() listed %s but Get() does not have it", name)
		}
		if len(tool.Parameters) == 0 {
			continue // tools without parameters accept any object; the
			// adapter defaults their declaration to {"type":"object"}
		}
		if !json.Valid(tool.Parameters) {
			t.Errorf("%s: parameters are not valid JSON: %s", name, tool.Parameters)
			continue
		}
		var s struct {
			Type       string                    `json:"type"`
			Properties map[string]map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(tool.Parameters, &s); err != nil {
			t.Errorf("%s: parameters do not fit the expected shape: %v", name, err)
			continue
		}
		if s.Type != "object" {
			t.Errorf("%s: schema type is %q, want \"object\"", name, s.Type)
		}
		// Every declared property must be checkable, or validation is a
		// no-op for it.
		for prop, def := range s.Properties {
			if def == nil {
				t.Errorf("%s: property %q has a null schema", name, prop)
				continue
			}
			if _, ok := def["type"]; !ok {
				t.Errorf("%s: property %q declares no type, so it is never checked", name, prop)
			}
		}
	}
}
