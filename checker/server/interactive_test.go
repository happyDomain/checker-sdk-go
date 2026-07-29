// Copyright 2020-2026 The happyDomain Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"git.happydns.org/checker-sdk-go/checker"
)

// interactiveProvider embeds testProvider and adds Interactive.
type interactiveProvider struct {
	*testProvider
	fields   []checker.CheckerOptionField
	parseFn  func(r *http.Request) (checker.CheckerOptions, error)
	parseErr error
}

func (p *interactiveProvider) RenderForm() []checker.CheckerOptionField {
	return p.fields
}

func (p *interactiveProvider) ParseForm(r *http.Request) (checker.CheckerOptions, error) {
	if p.parseErr != nil {
		return nil, p.parseErr
	}
	if p.parseFn != nil {
		return p.parseFn(r)
	}
	return checker.CheckerOptions{"domain": r.FormValue("domain")}, nil
}

func postForm(handler http.Handler, path string, values url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// minimalProvider implements only ObservationProvider.
type minimalProvider struct{ key checker.ObservationKey }

func (m *minimalProvider) Key() checker.ObservationKey { return m.key }
func (m *minimalProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	return nil, nil
}

func TestCheck_NotRegistered_WhenProviderLacksInterface(t *testing.T) {
	p := &minimalProvider{key: "test"}
	srv := New(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "GET", "/check", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /check without Interactive = %d, want 404", rec.Code)
	}
}

func TestCheck_Form_Renders(t *testing.T) {
	p := &interactiveProvider{
		testProvider: &testProvider{key: "test"},
		fields: []checker.CheckerOptionField{
			{Id: "domain", Type: "string", Label: "Domain name", Required: true, Placeholder: "example.com"},
			{Id: "verbose", Type: "bool", Label: "Verbose", Default: true},
			{Id: "flavor", Type: "string", Choices: []string{"a", "b"}, Default: "b"},
			{Id: "hidden", Type: "string", Hide: true},
		},
	}
	srv := New(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "GET", "/check", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /check = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`name="domain"`,
		`placeholder="example.com"`,
		`Domain name`,
		`type="checkbox"`,
		`name="verbose"`,
		` checked`,
		`<select id="flavor"`,
		`<option value="b" selected>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("form body missing %q", want)
		}
	}
	if strings.Contains(body, `name="hidden"`) {
		t.Errorf("hidden field should not be rendered")
	}
}

func TestCheck_Submit_Success(t *testing.T) {
	definition := &checker.CheckerDefinition{
		ID:   "test",
		Name: "Test Checker",
		Rules: []checker.CheckRule{
			&dummyRule{name: "rule1", desc: "first rule"},
		},
	}
	p := &interactiveProvider{
		testProvider: &testProvider{key: "test", definition: definition},
		fields:       []checker.CheckerOptionField{{Id: "domain", Type: "string"}},
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"example.com"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`Test Checker`,
		`Check states`,
		`rule1`,
		`rule1 passed`,
		`badge ok`,
		`Metrics`,
		`m1`,
		`Report`,
		`<iframe`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("result body missing %q", want)
		}
	}
}

func TestCheck_Submit_ParseError_RerendersForm(t *testing.T) {
	p := &interactiveProvider{
		testProvider: &testProvider{key: "test"},
		fields:       []checker.CheckerOptionField{{Id: "domain", Type: "string"}},
		parseErr:     errors.New("domain is required"),
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {""}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /check with bad input = %d, want 400", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "domain is required") {
		t.Errorf("body missing error message, got: %s", body)
	}
	if !strings.Contains(body, `name="domain"`) {
		t.Errorf("form not re-rendered on error")
	}
}

func TestCheck_Submit_CollectError(t *testing.T) {
	p := &interactiveProvider{
		testProvider: &testProvider{
			key: "test",
			collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
				return nil, errors.New("boom")
			},
		},
		fields: []checker.CheckerOptionField{{Id: "domain", Type: "string"}},
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"x"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200 (collect failure still renders a page)", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Collect failed") || !strings.Contains(body, "boom") {
		t.Errorf("body missing Collect error, got: %s", body)
	}
	if strings.Contains(body, "Check states") {
		t.Errorf("states section should not render when Collect failed")
	}
}

func TestCheck_NoReporters(t *testing.T) {
	// Provider implements Interactive and has a definition (so
	// /evaluate-like logic runs) but no HTMLReporter / MetricsReporter.
	bare := &bareInteractiveProvider{
		key: "test",
		def: &checker.CheckerDefinition{
			ID:    "test",
			Rules: []checker.CheckRule{&dummyRule{name: "r", desc: "r"}},
		},
	}
	srv := New(bare)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"x"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Check states") {
		t.Errorf("body missing states section")
	}
	if strings.Contains(body, "<iframe") {
		t.Errorf("body should not contain iframe when no HTML reporter")
	}
	if strings.Contains(body, "<h2>Metrics</h2>") {
		t.Errorf("body should not contain metrics section when no metrics reporter")
	}
}

// bareInteractiveProvider implements only the required interfaces
// (ObservationProvider, CheckerDefinitionProvider, Interactive),
// no reporters.
type bareInteractiveProvider struct {
	key checker.ObservationKey
	def *checker.CheckerDefinition
}

func (b *bareInteractiveProvider) Key() checker.ObservationKey { return b.key }
func (b *bareInteractiveProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	return map[string]string{"ok": "1"}, nil
}
func (b *bareInteractiveProvider) Definition() *checker.CheckerDefinition { return b.def }
func (b *bareInteractiveProvider) RenderForm() []checker.CheckerOptionField {
	return []checker.CheckerOptionField{{Id: "domain", Type: "string"}}
}
func (b *bareInteractiveProvider) ParseForm(r *http.Request) (checker.CheckerOptions, error) {
	return checker.CheckerOptions{"domain": r.FormValue("domain")}, nil
}

type siblingProvider struct {
	key        checker.ObservationKey
	id         string
	entriesOpt string
	gotOpts    checker.CheckerOptions
	payload    any
}

func (s *siblingProvider) Key() checker.ObservationKey { return s.key }
func (s *siblingProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	s.gotOpts = opts
	return s.payload, nil
}
func (s *siblingProvider) Definition() *checker.CheckerDefinition {
	return &checker.CheckerDefinition{
		ID: s.id,
		Options: checker.CheckerOptionsDocumentation{
			RunOpts: []checker.CheckerOptionDocumentation{
				{Id: s.entriesOpt, Type: "array", AutoFill: checker.AutoFillDiscoveryEntries},
			},
		},
	}
}

type primaryWithSibling struct {
	key     checker.ObservationKey
	def     *checker.CheckerDefinition
	entries []checker.DiscoveryEntry
	sibling checker.ObservationProvider
}

func (p *primaryWithSibling) Key() checker.ObservationKey { return p.key }
func (p *primaryWithSibling) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	return map[string]string{"primary": "ok"}, nil
}
func (p *primaryWithSibling) Definition() *checker.CheckerDefinition { return p.def }
func (p *primaryWithSibling) RenderForm() []checker.CheckerOptionField {
	return []checker.CheckerOptionField{{Id: "domain", Type: "string"}}
}
func (p *primaryWithSibling) ParseForm(r *http.Request) (checker.CheckerOptions, error) {
	return checker.CheckerOptions{"domain": r.FormValue("domain")}, nil
}
func (p *primaryWithSibling) DiscoverEntries(data any) ([]checker.DiscoveryEntry, error) {
	return p.entries, nil
}
func (p *primaryWithSibling) RelatedProviders() []checker.ObservationProvider {
	return []checker.ObservationProvider{p.sibling}
}

type relatedAssertRule struct {
	key checker.ObservationKey
}

func (r *relatedAssertRule) Name() string        { return "related_assert" }
func (r *relatedAssertRule) Description() string { return "" }
func (r *relatedAssertRule) Evaluate(ctx context.Context, obs checker.ObservationGetter, opts checker.CheckerOptions) []checker.CheckState {
	related, err := obs.GetRelated(ctx, r.key)
	if err != nil {
		return []checker.CheckState{{Status: checker.StatusError, Message: err.Error()}}
	}
	if len(related) == 0 {
		return []checker.CheckState{{Status: checker.StatusCrit, Message: "no related observation"}}
	}
	return []checker.CheckState{{Status: checker.StatusOK, Message: "saw related observation"}}
}

func TestCheck_Submit_RunsSiblingAndExposesRelated(t *testing.T) {
	sibling := &siblingProvider{
		key:        "sibling_key",
		id:         "sibling",
		entriesOpt: "endpoints",
		payload:    map[string]string{"sibling": "ok"},
	}
	entry := checker.DiscoveryEntry{Type: "fake.v1", Ref: "r1"}
	primary := &primaryWithSibling{
		key: "primary_key",
		def: &checker.CheckerDefinition{
			ID:    "primary",
			Rules: []checker.CheckRule{&relatedAssertRule{key: sibling.key}},
		},
		entries: []checker.DiscoveryEntry{entry},
		sibling: sibling,
	}

	srv := New(primary)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"example.com"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "saw related observation") {
		t.Errorf("rule did not see related observation; body:\n%s", body)
	}

	got, ok := sibling.gotOpts[sibling.entriesOpt].([]checker.DiscoveryEntry)
	if !ok {
		t.Fatalf("sibling opts missing %q or wrong type: %#v", sibling.entriesOpt, sibling.gotOpts[sibling.entriesOpt])
	}
	if len(got) != 1 || got[0].Ref != entry.Ref {
		t.Errorf("sibling saw entries %v, want [%v]", got, entry)
	}

	if v, _ := sibling.gotOpts["domain"].(string); v != "example.com" {
		t.Errorf("sibling did not receive primary domain opt, got %q", v)
	}
}

// interactiveStatesPeekingProvider implements Interactive + HTMLReporter
// and captures the ReportContext.States() seen at GetHTMLReport time.
type interactiveStatesPeekingProvider struct {
	key  checker.ObservationKey
	def  *checker.CheckerDefinition
	seen *[]checker.CheckState
}

func (p *interactiveStatesPeekingProvider) Key() checker.ObservationKey { return p.key }
func (p *interactiveStatesPeekingProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	return map[string]string{"ok": "1"}, nil
}
func (p *interactiveStatesPeekingProvider) Definition() *checker.CheckerDefinition { return p.def }
func (p *interactiveStatesPeekingProvider) RenderForm() []checker.CheckerOptionField {
	return []checker.CheckerOptionField{{Id: "domain", Type: "string"}}
}
func (p *interactiveStatesPeekingProvider) ParseForm(r *http.Request) (checker.CheckerOptions, error) {
	return checker.CheckerOptions{"domain": r.FormValue("domain")}, nil
}
func (p *interactiveStatesPeekingProvider) GetHTMLReport(ctx checker.ReportContext) (string, error) {
	if p.seen != nil {
		*p.seen = ctx.States()
	}
	return "<p>ok</p>", nil
}

// TestCheck_Submit_ThreadsStatesIntoReport verifies that CheckStates
// produced by evaluateRules during POST /check are threaded into the
// ReportContext handed to GetHTMLReport. Without this wiring, the /check
// UI can show states in its own section but the embedded report would
// have to re-derive severity/hints from Data.
func TestCheck_Submit_ThreadsStatesIntoReport(t *testing.T) {
	var seen []checker.CheckState
	p := &interactiveStatesPeekingProvider{
		key: "test",
		def: &checker.CheckerDefinition{
			ID:    "test",
			Rules: []checker.CheckRule{&dummyRule{name: "rule1", desc: "first"}},
		},
		seen: &seen,
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"example.com"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	if len(seen) != 1 {
		t.Fatalf("reporter saw %d states, want 1", len(seen))
	}
	if seen[0].RuleName != "rule1" {
		t.Errorf("state RuleName = %q, want %q", seen[0].RuleName, "rule1")
	}
	if seen[0].Status != checker.StatusOK {
		t.Errorf("state Status = %v, want %v", seen[0].Status, checker.StatusOK)
	}
}

func TestCheck_Submit_NoSibling_LeavesRelatedEmpty(t *testing.T) {
	p := &interactiveProvider{
		testProvider: &testProvider{
			key: "test",
			definition: &checker.CheckerDefinition{
				ID:    "test",
				Rules: []checker.CheckRule{&relatedAssertRule{key: "other"}},
			},
		},
		fields: []checker.CheckerOptionField{{Id: "domain", Type: "string"}},
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"example.com"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "no related observation") {
		t.Errorf("rule should have seen no related observation; body:\n%s", body)
	}
}

// --- rendering helpers ---

func TestStatusClass(t *testing.T) {
	tests := []struct {
		status checker.Status
		want   string
	}{
		{checker.StatusOK, "ok"},
		{checker.StatusInfo, "info"},
		{checker.StatusWarn, "warn"},
		{checker.StatusCrit, "crit"},
		{checker.StatusError, "error"},
		{checker.StatusUnknown, "unknown"},
		{checker.Status(99), "unknown"},
	}
	for _, tc := range tests {
		if got := statusClass(tc.status); got != tc.want {
			t.Errorf("statusClass(%v) = %q, want %q", tc.status, got, tc.want)
		}
	}
}

func TestDefaultString(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want string
	}{
		{"nil renders empty, not <nil>", nil, ""},
		{"string passthrough", "hello", "hello"},
		{"empty string", "", ""},
		{"true becomes the checkbox marker", true, "true"},
		{"false renders empty so the box stays unchecked", false, ""},
		{"number", 42, "42"},
		{"float", 3.5, "3.5"},
		{"slice", []string{"a", "b"}, "[a b]"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := defaultString(tc.in); got != tc.want {
				t.Errorf("defaultString(%#v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDefaultBool(t *testing.T) {
	tests := []struct {
		in   any
		want bool
	}{
		{true, true},
		{false, false},
		{nil, false},
		{"true", false}, // a string is not a bool: no coercion
		{1, false},
	}
	for _, tc := range tests {
		if got := defaultBool(tc.in); got != tc.want {
			t.Errorf("defaultBool(%#v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// allStatusRule emits one state per status so the result page exercises every
// badge class.
type allStatusRule struct{}

func (r *allStatusRule) Name() string        { return "all_status" }
func (r *allStatusRule) Description() string { return "" }
func (r *allStatusRule) Evaluate(ctx context.Context, obs checker.ObservationGetter, opts checker.CheckerOptions) []checker.CheckState {
	return []checker.CheckState{
		{Status: checker.StatusOK, Message: "fine", Subject: "s1"},
		{Status: checker.StatusInfo, Message: "fyi", Subject: "s2"},
		{Status: checker.StatusWarn, Message: "careful", Subject: "s3"},
		{Status: checker.StatusCrit, Message: "broken", Subject: "s4"},
		{Status: checker.StatusError, Message: "failed", Subject: "s5"},
		{Status: checker.StatusUnknown, Message: "dunno", Subject: "s6"},
	}
}

// TestCheck_Submit_RendersEveryStatusBadge verifies the result template maps
// every status to its own badge class.
func TestCheck_Submit_RendersEveryStatusBadge(t *testing.T) {
	p := &interactiveProvider{
		testProvider: &testProvider{
			key: "test",
			definition: &checker.CheckerDefinition{
				ID:    "test",
				Rules: []checker.CheckRule{&allStatusRule{}},
			},
		},
		fields: []checker.CheckerOptionField{{Id: "domain", Type: "string"}},
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"example.com"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, class := range []string{"badge ok", "badge info", "badge warn", "badge crit", "badge error", "badge unknown"} {
		if !strings.Contains(body, class) {
			t.Errorf("result body missing %q", class)
		}
	}
	for _, subject := range []string{"s1", "s6"} {
		if !strings.Contains(body, subject) {
			t.Errorf("result body missing subject %q", subject)
		}
	}
}

// TestCheck_Form_RendersDefaults covers defaultString / defaultBool through
// the form template: an unset default must not leak a literal "<nil>".
func TestCheck_Form_RendersDefaults(t *testing.T) {
	p := &interactiveProvider{
		testProvider: &testProvider{key: "test"},
		fields: []checker.CheckerOptionField{
			{Id: "nodefault", Type: "string"},
			{Id: "unchecked", Type: "bool", Default: false},
			{Id: "numeric", Type: "number", Default: 53},
		},
	}
	srv := New(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "GET", "/check", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /check = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "<nil>") {
		t.Errorf("form leaked a literal <nil> for an unset default:\n%s", body)
	}
	if !strings.Contains(body, `value="53"`) {
		t.Errorf("form missing the numeric default, got:\n%s", body)
	}
}

// --- submit error paths ---

// TestCheck_Submit_MalformedForm covers the ParseForm failure branch: a body
// with invalid percent-escaping must re-render the form with an error rather
// than 500.
func TestCheck_Submit_MalformedForm(t *testing.T) {
	p := &interactiveProvider{
		testProvider: &testProvider{key: "test"},
		fields:       []checker.CheckerOptionField{{Id: "domain", Type: "string"}},
	}
	srv := New(p)
	defer srv.Close()

	req := httptest.NewRequest("POST", "/check", strings.NewReader("domain=%zz"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /check with a malformed body = %d, want 400", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "invalid form") {
		t.Errorf("body missing the parse error, got:\n%s", body)
	}
	if !strings.Contains(body, `name="domain"`) {
		t.Errorf("form not re-rendered after a parse error")
	}
}

// TestCheck_Submit_UnmarshalableResult covers the marshal failure branch on
// the interactive path: the page must report it like a collect failure.
func TestCheck_Submit_UnmarshalableResult(t *testing.T) {
	p := &interactiveProvider{
		testProvider: &testProvider{
			key: "test",
			collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
				return make(chan int), nil
			},
		},
		fields: []checker.CheckerOptionField{{Id: "domain", Type: "string"}},
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"x"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Collect failed") || !strings.Contains(body, "marshal") {
		t.Errorf("body missing the marshal failure, got:\n%s", body)
	}
}

// TestCheck_Submit_ReporterErrors verifies a failing HTML report or metrics
// extraction is surfaced on the page without hiding the states that did
// succeed.
func TestCheck_Submit_ReporterErrors(t *testing.T) {
	p := &interactiveProvider{
		testProvider: &testProvider{
			key: "test",
			definition: &checker.CheckerDefinition{
				ID:    "test",
				Rules: []checker.CheckRule{&dummyRule{name: "rule1", desc: "first"}},
			},
			htmlFn: func(raw json.RawMessage) (string, error) {
				return "", errors.New("html boom")
			},
			metricsFn: func(raw json.RawMessage, at time.Time) ([]checker.CheckMetric, error) {
				return nil, errors.New("metrics boom")
			},
		},
		fields: []checker.CheckerOptionField{{Id: "domain", Type: "string"}},
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"x"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"html boom", "metrics boom", "rule1 passed"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q, got:\n%s", want, body)
		}
	}
	if strings.Contains(body, "<iframe") {
		t.Errorf("body should not embed a report iframe when rendering failed")
	}
}

// --- sibling collection resilience ---

// configurablePrimary is an interactive primary whose sibling list and
// discovery behaviour can be varied per test.
type configurablePrimary struct {
	def       *checker.CheckerDefinition
	siblings  []checker.ObservationProvider
	entries   []checker.DiscoveryEntry
	entriesFn func(data any) ([]checker.DiscoveryEntry, error)
}

func (p *configurablePrimary) Key() checker.ObservationKey { return "primary_key" }
func (p *configurablePrimary) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	return map[string]string{"primary": "ok"}, nil
}
func (p *configurablePrimary) Definition() *checker.CheckerDefinition { return p.def }
func (p *configurablePrimary) RenderForm() []checker.CheckerOptionField {
	return []checker.CheckerOptionField{{Id: "domain", Type: "string"}}
}
func (p *configurablePrimary) ParseForm(r *http.Request) (checker.CheckerOptions, error) {
	return checker.CheckerOptions{"domain": r.FormValue("domain")}, nil
}
func (p *configurablePrimary) RelatedProviders() []checker.ObservationProvider { return p.siblings }
func (p *configurablePrimary) DiscoverEntries(data any) ([]checker.DiscoveryEntry, error) {
	if p.entriesFn != nil {
		return p.entriesFn(data)
	}
	return p.entries, nil
}

// failingSibling is a sibling provider whose Collect returns whatever the
// test dictates.
type failingSibling struct {
	key     checker.ObservationKey
	payload any
	err     error
	gotOpts checker.CheckerOptions
}

func (s *failingSibling) Key() checker.ObservationKey { return s.key }
func (s *failingSibling) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	s.gotOpts = opts
	return s.payload, s.err
}

// TestCheck_Submit_EmptySiblingList covers the short-circuit when a provider
// declares Siblings but returns none.
func TestCheck_Submit_EmptySiblingList(t *testing.T) {
	p := &configurablePrimary{
		def: &checker.CheckerDefinition{
			ID:    "primary",
			Rules: []checker.CheckRule{&relatedAssertRule{key: "anything"}},
		},
		siblings: nil,
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"example.com"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "no related observation") {
		t.Errorf("rule should have seen no related observation; body:\n%s", rec.Body.String())
	}
}

// TestCheck_Submit_SiblingCollectError verifies a failing sibling is skipped
// so the primary result still reaches the user, as documented on Siblings.
func TestCheck_Submit_SiblingCollectError(t *testing.T) {
	broken := &failingSibling{key: "broken_key", err: errors.New("sibling down")}
	ok := &failingSibling{key: "ok_key", payload: map[string]string{"sibling": "ok"}}
	p := &configurablePrimary{
		def: &checker.CheckerDefinition{
			ID:    "primary",
			Rules: []checker.CheckRule{&relatedAssertRule{key: "ok_key"}},
		},
		siblings: []checker.ObservationProvider{broken, ok},
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"example.com"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200 (a failing sibling must not fail the check)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "saw related observation") {
		t.Errorf("the healthy sibling's observation did not reach the rule; body:\n%s", rec.Body.String())
	}
}

// TestCheck_Submit_SiblingMarshalError covers the sibling whose payload
// cannot be serialized: it is skipped like a Collect failure.
func TestCheck_Submit_SiblingMarshalError(t *testing.T) {
	unserializable := &failingSibling{key: "bad_key", payload: make(chan int)}
	p := &configurablePrimary{
		def: &checker.CheckerDefinition{
			ID:    "primary",
			Rules: []checker.CheckRule{&relatedAssertRule{key: "bad_key"}},
		},
		siblings: []checker.ObservationProvider{unserializable},
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"example.com"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "no related observation") {
		t.Errorf("an unserializable sibling payload must be skipped; body:\n%s", rec.Body.String())
	}
}

// TestCheck_Submit_DiscoverEntriesError verifies siblings still run when the
// primary's entry derivation fails: they simply receive no discovery entries.
func TestCheck_Submit_DiscoverEntriesError(t *testing.T) {
	sibling := &siblingProvider{
		key:        "sibling_key",
		id:         "sibling",
		entriesOpt: "endpoints",
		payload:    map[string]string{"sibling": "ok"},
	}
	p := &configurablePrimary{
		def: &checker.CheckerDefinition{
			ID:    "primary",
			Rules: []checker.CheckRule{&relatedAssertRule{key: sibling.key}},
		},
		siblings: []checker.ObservationProvider{sibling},
		entriesFn: func(data any) ([]checker.DiscoveryEntry, error) {
			return nil, errors.New("cannot derive entries")
		},
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"example.com"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "saw related observation") {
		t.Errorf("sibling should still have run; body:\n%s", rec.Body.String())
	}
	if _, ok := sibling.gotOpts[sibling.entriesOpt]; ok {
		t.Errorf("sibling received discovery entries %v despite the derivation failure", sibling.gotOpts[sibling.entriesOpt])
	}
}

// TestCheck_Submit_SiblingOptionsAreIsolated verifies each sibling gets its
// own copy of the options, so one sibling's discovery-entry injection cannot
// leak into another's.
func TestCheck_Submit_SiblingOptionsAreIsolated(t *testing.T) {
	withEntries := &siblingProvider{
		key:        "with_entries",
		id:         "a",
		entriesOpt: "endpoints",
		payload:    map[string]string{"a": "ok"},
	}
	plain := &failingSibling{key: "plain", payload: map[string]string{"b": "ok"}}
	p := &configurablePrimary{
		def: &checker.CheckerDefinition{
			ID:    "primary",
			Rules: []checker.CheckRule{&relatedAssertRule{key: "plain"}},
		},
		siblings: []checker.ObservationProvider{withEntries, plain},
		entries:  []checker.DiscoveryEntry{{Type: "fake.v1", Ref: "r1"}},
	}
	srv := New(p)
	defer srv.Close()

	rec := postForm(srv.Handler(), "/check", url.Values{"domain": {"example.com"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /check = %d, want 200", rec.Code)
	}
	if _, ok := withEntries.gotOpts["endpoints"]; !ok {
		t.Error("the sibling declaring an AutoFillDiscoveryEntries option did not receive the entries")
	}
	// The second sibling declares no such option, so nothing must have been
	// injected into its copy — cloneOptions gives each sibling its own map.
	if v, ok := plain.gotOpts["endpoints"]; ok {
		t.Errorf("entries leaked into a sibling that never declared the option: %v", v)
	}
	if got, _ := plain.gotOpts["domain"].(string); got != "example.com" {
		t.Errorf("sibling domain opt = %q, want \"example.com\"", got)
	}
}

// TestRenderHTML_TemplateError covers renderHTML's failure path: a template
// that cannot execute must produce a 500 and no partial body, rather than
// streaming half a page to the browser.
func TestRenderHTML_TemplateError(t *testing.T) {
	tpl := template.Must(template.New("boom").Parse(`before {{.Missing.Field}} after`))
	rec := httptest.NewRecorder()

	renderHTML(rec, http.StatusOK, tpl, struct{}{})

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("renderHTML with a failing template = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	if strings.Contains(rec.Body.String(), "before") {
		t.Errorf("partial output leaked to the client: %q", rec.Body.String())
	}
}

// TestRenderHTML_Success pins the nominal path: buffered output, HTML content
// type, and the caller's status code.
func TestRenderHTML_Success(t *testing.T) {
	tpl := template.Must(template.New("ok").Parse(`<p>{{.Msg}}</p>`))
	rec := httptest.NewRecorder()

	renderHTML(rec, http.StatusBadRequest, tpl, struct{ Msg string }{"hi"})

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/html; charset=utf-8", ct)
	}
	if rec.Body.String() != "<p>hi</p>" {
		t.Errorf("body = %q, want \"<p>hi</p>\"", rec.Body.String())
	}
}
