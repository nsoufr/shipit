package harness

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJSONEventContract(t *testing.T) {
	for _, tc := range []struct {
		input string
		kind  EventKind
	}{
		{`{"type":"progress"}`, EventProgress},
		{`{"type":"result","status":"failure"}`, EventResult},
		{`{"type":"result","status":"success","continuation":{"session_id":"opaque/id","context":"Another:opaque token"}}`, EventResult},
		{`{"type":"unknown","future":{"data":1}}`, EventUnknown},
		{`{"type":"progress","status":"success"}`, EventMalformed},
		{`{"type":"progress","type":"result"}`, EventMalformed},
		{`{"type":"result","status":"approved"}`, EventMalformed},
		{`{"type":"result","status":"success","continuation":{"session_id":"bad\u0000token"}}`, EventMalformed},
		{`{"type":"result","status":"success","continuation":{"context":"` + strings.Repeat("x", 1025) + `"}}`, EventMalformed},
		{`{"type":"progress"} trailing`, EventMalformed},
		{`{"type":null}`, EventMalformed},
		{`[1]`, EventMalformed},
		{`{"time":17}`, EventMalformed},
	} {
		if got := DecodeJSONEvent([]byte(tc.input)); got.Kind != tc.kind {
			t.Errorf("%s yielded %v, want %v", tc.input, got, tc.kind)
		}
	}
	got := DecodeJSONEvent([]byte(`{"type":"result","status":"success","continuation":{"session_id":"Opaque/id","context":"sample context"}}`))
	if got.Result == nil || got.Result.Continuation.SessionID != "Opaque/id" || got.Result.Continuation.Context != "sample context" {
		t.Fatalf("continuation changed in normalization: %+v", got)
	}
}

func TestInvocationRequiresExplicitSafeContract(t *testing.T) {
	valid := Invocation{Adapter: "synthetic-01", Executable: filepath.Join(t.TempDir(), "literal executable"),
		Args: []string{"x; y", "line\nbreak"}, Env: []string{"VALUE=a=b", "EMPTY="}, Timeout: time.Hour, Decode: DecodeJSONEvent}
	if !valid.Valid() {
		t.Fatal("valid structured invocation was rejected")
	}
	for _, tc := range []struct {
		name   string
		change func(*Invocation)
	}{
		{"no adapter", func(i *Invocation) { i.Adapter = "" }},
		{"adapter prose", func(i *Invocation) { i.Adapter = "SYNTH safe" }},
		{"executable lookup", func(i *Invocation) { i.Executable = "untrusted-path-lookup" }},
		{"executable nul", func(i *Invocation) { i.Executable += "\x00" }},
		{"nul argument", func(i *Invocation) { i.Args = []string{"x\x00y"} }},
		{"missing env separator", func(i *Invocation) { i.Env = []string{"UNDECLARED"} }},
		{"missing env name", func(i *Invocation) { i.Env = []string{"=oops"} }},
		{"nul env", func(i *Invocation) { i.Env = []string{"VALUE=x\x00y"} }},
		{"duplicate env key", func(i *Invocation) { i.Env = []string{"A=1", "A=2"} }},
		{"missing timeout", func(i *Invocation) { i.Timeout = 0 }},
		{"missing decoder", func(i *Invocation) { i.Decode = nil }},
		{"empty sensitive value", func(i *Invocation) { i.SensitiveValues = []string{""} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := valid
			tc.change(&invalid)
			if invalid.Valid() {
				t.Fatal("invalid invocation was accepted")
			}
		})
	}
}

func TestScrubOverlappingSensitiveValues(t *testing.T) {
	cases := []struct {
		name   string
		data   string
		values []string
		want   string
	}{
		{"shorter value inside cut-off longer value", "prefix:large-secret-pass", []string{"pass", "large-secret-pass-more"}, "prefix:" + strings.Repeat("\x00", len("large-secret-pass"))},
		{"shorter value listed before complete longer value", "prefix:large-secret-pass-more:end", []string{"pass", "large-secret-pass-more"}, "prefix:" + strings.Repeat("\x00", len("large-secret-pass-more")) + ":end"},
		{"overlap crossing both complete values", "prefix:ABCD:end", []string{"ABC", "BCD"}, "prefix:" + strings.Repeat("\x00", len("ABCD")) + ":end"},
		{"self-overlap", "prefix:ABABA:end", []string{"ABA"}, "prefix:" + strings.Repeat("\x00", 5) + ":end"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.data)
			got, redacted := Scrub(raw, tc.values)
			if !redacted || string(got) != tc.want || string(raw) != tc.data {
				t.Fatalf("redacted=%v, capture=%q, original=%q, want %q", redacted, got, raw, tc.want)
			}
		})
	}
}
