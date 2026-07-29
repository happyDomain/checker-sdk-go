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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"git.happydns.org/checker-sdk-go/checker"
)

// --- test doubles ---

type testProvider struct {
	key        checker.ObservationKey
	collectFn  func(ctx context.Context, opts checker.CheckerOptions) (any, error)
	definition *checker.CheckerDefinition
	htmlFn     func(raw json.RawMessage) (string, error)
	metricsFn  func(raw json.RawMessage, t time.Time) ([]checker.CheckMetric, error)
}

func (p *testProvider) Key() checker.ObservationKey { return p.key }
func (p *testProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	if p.collectFn != nil {
		return p.collectFn(ctx, opts)
	}
	return map[string]string{"result": "ok"}, nil
}
func (p *testProvider) Definition() *checker.CheckerDefinition { return p.definition }
func (p *testProvider) GetHTMLReport(ctx checker.ReportContext) (string, error) {
	if p.htmlFn != nil {
		return p.htmlFn(ctx.Data())
	}
	return "<h1>report</h1>", nil
}
func (p *testProvider) ExtractMetrics(ctx checker.ReportContext, t time.Time) ([]checker.CheckMetric, error) {
	if p.metricsFn != nil {
		return p.metricsFn(ctx.Data(), t)
	}
	return []checker.CheckMetric{{Name: "m1", Value: 1.0, Timestamp: t}}, nil
}

// dummyRule is a minimal CheckRule for testing evaluate.
type dummyRule struct {
	name string
	desc string
}

func (r *dummyRule) Name() string        { return r.name }
func (r *dummyRule) Description() string { return r.desc }
func (r *dummyRule) Evaluate(ctx context.Context, obs checker.ObservationGetter, opts checker.CheckerOptions) []checker.CheckState {
	return []checker.CheckState{{Status: checker.StatusOK, Message: r.name + " passed"}}
}

// codedRule emits a CheckState with a pre-set Code, to verify the server
// stamps RuleName without clobbering rule-provided codes.
type codedRule struct {
	name, code string
}

func (r *codedRule) Name() string        { return r.name }
func (r *codedRule) Description() string { return "" }
func (r *codedRule) Evaluate(ctx context.Context, obs checker.ObservationGetter, opts checker.CheckerOptions) []checker.CheckState {
	return []checker.CheckState{{Status: checker.StatusWarn, Code: r.code, Message: "coded finding"}}
}

// stubProvider is a minimal ObservationProvider that does not implement
// CheckerDefinitionProvider, used to verify conditional endpoint registration.
type stubProvider struct {
	key checker.ObservationKey
}

func (s stubProvider) Key() checker.ObservationKey { return s.key }
func (s stubProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	return nil, nil
}

// --- helpers ---

func newTestServer(p *testProvider) *Server {
	return New(p)
}

func doRequest(handler http.Handler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// --- tests ---

func TestServer_Health(t *testing.T) {
	p := &testProvider{key: "test", definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}}}
	srv := newTestServer(p)
	defer srv.Close()
	rec := doRequest(srv.Handler(), "GET", "/health", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.HealthResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	if resp.Status != "ok" {
		t.Errorf("GET /health status = %q, want \"ok\"", resp.Status)
	}
	if resp.NumCPU <= 0 {
		t.Errorf("NumCPU = %d, want > 0", resp.NumCPU)
	}
	if resp.Uptime < 0 {
		t.Errorf("Uptime = %v, want >= 0", resp.Uptime)
	}
	if resp.InFlight != 0 {
		t.Errorf("InFlight = %d on fresh server, want 0", resp.InFlight)
	}
	if resp.TotalRequests != 0 {
		t.Errorf("TotalRequests = %d on fresh server, want 0", resp.TotalRequests)
	}
	if resp.LoadAvg != [3]float64{0, 0, 0} {
		t.Errorf("LoadAvg = %v on fresh server, want all zero", resp.LoadAvg)
	}
}

func TestServer_Health_TracksInFlight(t *testing.T) {
	release := make(chan struct{})
	var collectEntered sync.WaitGroup
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
		collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
			collectEntered.Done()
			<-release
			return map[string]string{"ok": "1"}, nil
		},
	}
	srv := newTestServer(p)
	defer srv.Close()
	handler := srv.Handler()

	const n = 3
	collectEntered.Add(n)
	var clientsDone sync.WaitGroup
	clientsDone.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer clientsDone.Done()
			doRequest(handler, "POST", "/collect", checker.ExternalCollectRequest{Key: "test"}, nil)
		}()
	}

	// Wait for all n handlers to be inside collectFn (== all n in-flight).
	collectEntered.Wait()

	// Record /health mid-flight. Also hammer it to verify /health polls
	// do not inflate InFlight or TotalRequests.
	var mid checker.HealthResponse
	for i := 0; i < 5; i++ {
		rec := doRequest(handler, "GET", "/health", nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /health = %d, want %d", rec.Code, http.StatusOK)
		}
		if err := json.NewDecoder(rec.Body).Decode(&mid); err != nil {
			t.Fatalf("decode /health: %v", err)
		}
	}
	if mid.InFlight != n {
		t.Errorf("mid-flight InFlight = %d, want %d", mid.InFlight, n)
	}
	if mid.TotalRequests != n {
		t.Errorf("mid-flight TotalRequests = %d, want %d (health polls must not count)", mid.TotalRequests, n)
	}

	// Release all work and wait for clients to return.
	close(release)
	clientsDone.Wait()

	rec := doRequest(handler, "GET", "/health", nil, nil)
	var after checker.HealthResponse
	if err := json.NewDecoder(rec.Body).Decode(&after); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	if after.InFlight != 0 {
		t.Errorf("post-flight InFlight = %d, want 0", after.InFlight)
	}
	if after.TotalRequests != n {
		t.Errorf("post-flight TotalRequests = %d, want %d", after.TotalRequests, n)
	}
	if after.Uptime < mid.Uptime {
		t.Errorf("Uptime went backwards: mid=%v after=%v", mid.Uptime, after.Uptime)
	}
}

func TestUpdateLoadAvg(t *testing.T) {
	load := [3]float64{0, 0, 0}
	for i := 0; i < 20; i++ {
		load = updateLoadAvg(load, 5)
	}
	if !(load[0] > load[1] && load[1] > load[2]) {
		t.Errorf("expected load[0] > load[1] > load[2], got %v", load)
	}
	for i, v := range load {
		if v <= 0 {
			t.Errorf("load[%d] = %v, want > 0", i, v)
		}
		if v >= 5 {
			t.Errorf("load[%d] = %v, want < 5 (not yet converged)", i, v)
		}
	}

	// Constant sample of zero from a non-zero state must decay toward zero.
	decaying := load
	for i := 0; i < 50; i++ {
		decaying = updateLoadAvg(decaying, 0)
	}
	for i := range decaying {
		if decaying[i] >= load[i] {
			t.Errorf("decaying[%d] = %v, want < %v", i, decaying[i], load[i])
		}
	}
}

func TestServer_Close_Idempotent(t *testing.T) {
	p := &testProvider{key: "test", definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}}}
	srv := newTestServer(p)
	done := make(chan error, 2)
	go func() { done <- srv.Close() }()
	go func() { done <- srv.Close() }()
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Close() returned %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close() deadlocked")
		}
	}
}

func TestServer_Collect_Success(t *testing.T) {
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
		collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
			return map[string]int{"count": 42}, nil
		},
	}
	srv := newTestServer(p)
	rec := doRequest(srv.Handler(), "POST", "/collect", checker.ExternalCollectRequest{
		Key:     "test",
		Options: checker.CheckerOptions{"a": "b"},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /collect = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.ExternalCollectResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if resp.Error != "" {
		t.Errorf("POST /collect error = %q, want empty", resp.Error)
	}
	if resp.Data == nil {
		t.Fatal("POST /collect data is nil")
	}
}

func TestServer_Collect_ProviderError(t *testing.T) {
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
		collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
			return nil, errors.New("provider failed")
		},
	}
	srv := newTestServer(p)
	rec := doRequest(srv.Handler(), "POST", "/collect", checker.ExternalCollectRequest{Key: "test"}, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("POST /collect = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	var resp checker.ExternalCollectResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if resp.Error == "" {
		t.Error("expected error in response, got empty")
	}
}

func TestServer_Collect_BadBody(t *testing.T) {
	p := &testProvider{key: "test", definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}}}
	srv := newTestServer(p)
	req := httptest.NewRequest("POST", "/collect", bytes.NewBufferString("{invalid"))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("POST /collect bad body = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestServer_Definition(t *testing.T) {
	def := &checker.CheckerDefinition{
		ID:   "test-checker",
		Name: "Test Checker",
		Rules: []checker.CheckRule{
			&dummyRule{name: "rule1", desc: "first rule"},
		},
	}
	p := &testProvider{key: "test", definition: def}
	srv := newTestServer(p)
	rec := doRequest(srv.Handler(), "GET", "/definition", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /definition = %d, want %d", rec.Code, http.StatusOK)
	}
	var got checker.CheckerDefinition
	json.NewDecoder(rec.Body).Decode(&got)
	if got.ID != "test-checker" {
		t.Errorf("definition ID = %q, want \"test-checker\"", got.ID)
	}
	if len(got.RulesInfo) != 1 {
		t.Errorf("definition rules = %d, want 1", len(got.RulesInfo))
	}
}

func TestServer_Evaluate(t *testing.T) {
	def := &checker.CheckerDefinition{
		ID:   "test-checker",
		Name: "Test Checker",
		Rules: []checker.CheckRule{
			&dummyRule{name: "rule1", desc: "first rule"},
			&dummyRule{name: "rule2", desc: "second rule"},
		},
	}
	p := &testProvider{key: "test", definition: def}
	srv := newTestServer(p)

	rec := doRequest(srv.Handler(), "POST", "/evaluate", checker.ExternalEvaluateRequest{
		Observations: map[checker.ObservationKey]json.RawMessage{
			"test": json.RawMessage(`{"count":42}`),
		},
		Options: checker.CheckerOptions{},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /evaluate = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.ExternalEvaluateResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.States) != 2 {
		t.Fatalf("evaluate states = %d, want 2", len(resp.States))
	}
	if resp.States[0].RuleName != "rule1" {
		t.Errorf("evaluate state[0].RuleName = %q, want \"rule1\"", resp.States[0].RuleName)
	}
	if resp.States[0].Code != "" {
		t.Errorf("evaluate state[0].Code = %q, want empty (rule did not set one)", resp.States[0].Code)
	}
}

func TestServer_Evaluate_DisabledRule(t *testing.T) {
	def := &checker.CheckerDefinition{
		ID: "test-checker",
		Rules: []checker.CheckRule{
			&dummyRule{name: "rule1", desc: "first"},
			&dummyRule{name: "rule2", desc: "second"},
		},
	}
	p := &testProvider{key: "test", definition: def}
	srv := newTestServer(p)

	rec := doRequest(srv.Handler(), "POST", "/evaluate", checker.ExternalEvaluateRequest{
		Observations: map[checker.ObservationKey]json.RawMessage{
			"test": json.RawMessage(`{}`),
		},
		EnabledRules: map[string]bool{"rule1": false},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /evaluate = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.ExternalEvaluateResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.States) != 1 {
		t.Fatalf("evaluate with disabled rule: states = %d, want 1", len(resp.States))
	}
	if resp.States[0].RuleName != "rule2" {
		t.Errorf("remaining state rule name = %q, want \"rule2\"", resp.States[0].RuleName)
	}
}

func TestServer_Evaluate_RulePreservesCode(t *testing.T) {
	def := &checker.CheckerDefinition{
		ID: "test-checker",
		Rules: []checker.CheckRule{
			&codedRule{name: "ruleA", code: "too_many_lookups"},
		},
	}
	p := &testProvider{key: "test", definition: def}
	srv := newTestServer(p)

	rec := doRequest(srv.Handler(), "POST", "/evaluate", checker.ExternalEvaluateRequest{
		Observations: map[checker.ObservationKey]json.RawMessage{"test": json.RawMessage(`{}`)},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /evaluate = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.ExternalEvaluateResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.States) != 1 {
		t.Fatalf("states = %d, want 1", len(resp.States))
	}
	if resp.States[0].RuleName != "ruleA" {
		t.Errorf("state.RuleName = %q, want \"ruleA\"", resp.States[0].RuleName)
	}
	if resp.States[0].Code != "too_many_lookups" {
		t.Errorf("state.Code = %q, want \"too_many_lookups\" (rule-set code must be preserved)", resp.States[0].Code)
	}
}

func TestServer_Report_HTML(t *testing.T) {
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test-checker", Rules: []checker.CheckRule{}},
		htmlFn: func(raw json.RawMessage) (string, error) {
			return "<p>hello</p>", nil
		},
	}
	srv := newTestServer(p)
	rec := doRequest(srv.Handler(), "POST", "/report", checker.ExternalReportRequest{
		Key:  "test",
		Data: json.RawMessage(`{}`),
	}, map[string]string{"Accept": "text/html"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /report html = %d, want %d", rec.Code, http.StatusOK)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	if body := rec.Body.String(); body != "<p>hello</p>" {
		t.Errorf("body = %q, want \"<p>hello</p>\"", body)
	}
}

func TestServer_Report_Metrics(t *testing.T) {
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test-checker", Rules: []checker.CheckRule{}},
	}
	srv := newTestServer(p)
	rec := doRequest(srv.Handler(), "POST", "/report", checker.ExternalReportRequest{
		Key:  "test",
		Data: json.RawMessage(`{}`),
	}, map[string]string{"Accept": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /report metrics = %d, want %d", rec.Code, http.StatusOK)
	}
	var metrics []checker.CheckMetric
	json.NewDecoder(rec.Body).Decode(&metrics)
	if len(metrics) != 1 {
		t.Errorf("metrics count = %d, want 1", len(metrics))
	}
}

// TestServer_Report_Related verifies the remote /report path wires
// ExternalReportRequest.Related through to the provider's ReportContext,
// the fix for the "remote checkers can't see related observations" gap.
func TestServer_Report_Related(t *testing.T) {
	var gotRelated []checker.RelatedObservation
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test-checker", Rules: []checker.CheckRule{}},
	}
	// Replace htmlFn with one that peeks at a related key. We can't do that
	// directly through testProvider's htmlFn (which only sees raw), so
	// bind to GetHTMLReport via an inline wrapper: use a per-test provider
	// that captures the ReportContext before delegating to the template.
	srv := New(&relatedPeekingProvider{
		base:   p,
		target: &gotRelated,
	})
	defer srv.Close()

	req := checker.ExternalReportRequest{
		Key:  "test",
		Data: json.RawMessage(`{}`),
		Related: map[checker.ObservationKey][]checker.RelatedObservation{
			"tls_probes": {
				{CheckerID: "tls", Key: "tls_probes", Data: json.RawMessage(`{"ok":true}`), Ref: "ep-1"},
			},
		},
	}
	rec := doRequest(srv.Handler(), "POST", "/report", req, map[string]string{"Accept": "text/html"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /report = %d, want 200", rec.Code)
	}
	if len(gotRelated) != 1 {
		t.Fatalf("provider saw %d related observations, want 1", len(gotRelated))
	}
	if gotRelated[0].CheckerID != "tls" || string(gotRelated[0].Data) != `{"ok":true}` {
		t.Errorf("related mismatch: got %+v", gotRelated[0])
	}
}

// relatedPeekingProvider forwards to a base testProvider but copies the
// Related("tls_probes") slice observed at GetHTMLReport time into target.
type relatedPeekingProvider struct {
	base   *testProvider
	target *[]checker.RelatedObservation
}

func (p *relatedPeekingProvider) Key() checker.ObservationKey { return p.base.Key() }
func (p *relatedPeekingProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	return p.base.Collect(ctx, opts)
}
func (p *relatedPeekingProvider) Definition() *checker.CheckerDefinition { return p.base.definition }
func (p *relatedPeekingProvider) GetHTMLReport(ctx checker.ReportContext) (string, error) {
	*p.target = ctx.Related("tls_probes")
	return "<p>ok</p>", nil
}

// statesPeekingProvider captures the ReportContext's States slice at
// GetHTMLReport / ExtractMetrics time.
type statesPeekingProvider struct {
	base       *testProvider
	htmlSeen   *[]checker.CheckState
	metricSeen *[]checker.CheckState
}

func (p *statesPeekingProvider) Key() checker.ObservationKey { return p.base.Key() }
func (p *statesPeekingProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	return p.base.Collect(ctx, opts)
}
func (p *statesPeekingProvider) Definition() *checker.CheckerDefinition { return p.base.definition }
func (p *statesPeekingProvider) GetHTMLReport(ctx checker.ReportContext) (string, error) {
	if p.htmlSeen != nil {
		*p.htmlSeen = ctx.States()
	}
	return "<p>ok</p>", nil
}
func (p *statesPeekingProvider) ExtractMetrics(ctx checker.ReportContext, t time.Time) ([]checker.CheckMetric, error) {
	if p.metricSeen != nil {
		*p.metricSeen = ctx.States()
	}
	return []checker.CheckMetric{{Name: "m1", Value: 1.0, Timestamp: t}}, nil
}

// TestServer_Report_States_HTML verifies ExternalReportRequest.States is
// threaded into the ReportContext seen by the HTML reporter.
func TestServer_Report_States_HTML(t *testing.T) {
	var seen []checker.CheckState
	base := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test-checker", Rules: []checker.CheckRule{}},
	}
	srv := New(&statesPeekingProvider{base: base, htmlSeen: &seen})
	defer srv.Close()

	states := []checker.CheckState{
		{Status: checker.StatusCrit, Message: "broken", RuleName: "r1", Code: "bad", Subject: "host.example"},
	}
	req := checker.ExternalReportRequest{
		Key:    "test",
		Data:   json.RawMessage(`{}`),
		States: states,
	}
	rec := doRequest(srv.Handler(), "POST", "/report", req, map[string]string{"Accept": "text/html"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /report = %d, want 200", rec.Code)
	}
	if len(seen) != 1 || seen[0].RuleName != "r1" || seen[0].Code != "bad" || seen[0].Subject != "host.example" {
		t.Errorf("reporter saw states = %+v, want single state {RuleName:r1, Code:bad, Subject:host.example}", seen)
	}
}

// TestServer_Report_States_Metrics verifies the States passthrough on the
// metrics path as well.
func TestServer_Report_States_Metrics(t *testing.T) {
	var seen []checker.CheckState
	base := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test-checker", Rules: []checker.CheckRule{}},
	}
	srv := New(&statesPeekingProvider{base: base, metricSeen: &seen})
	defer srv.Close()

	req := checker.ExternalReportRequest{
		Key:    "test",
		Data:   json.RawMessage(`{}`),
		States: []checker.CheckState{{Status: checker.StatusWarn, RuleName: "r1"}},
	}
	rec := doRequest(srv.Handler(), "POST", "/report", req, map[string]string{"Accept": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /report = %d, want 200", rec.Code)
	}
	if len(seen) != 1 || seen[0].RuleName != "r1" {
		t.Errorf("reporter saw states = %+v, want single state with RuleName=r1", seen)
	}
}

// TestServer_Report_States_Absent verifies that omitting States in the
// request yields a nil States() slice on the reporter side (graceful
// degradation for hosts that don't thread evaluate→report yet).
func TestServer_Report_States_Absent(t *testing.T) {
	seen := []checker.CheckState{{Status: checker.StatusOK}} // non-nil sentinel
	base := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test-checker", Rules: []checker.CheckRule{}},
	}
	srv := New(&statesPeekingProvider{base: base, htmlSeen: &seen})
	defer srv.Close()

	req := checker.ExternalReportRequest{Key: "test", Data: json.RawMessage(`{}`)}
	rec := doRequest(srv.Handler(), "POST", "/report", req, map[string]string{"Accept": "text/html"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /report = %d, want 200", rec.Code)
	}
	if seen != nil {
		t.Errorf("States() = %+v, want nil when ExternalReportRequest.States is absent", seen)
	}
}

func TestServer_Report_BadBody(t *testing.T) {
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test-checker", Rules: []checker.CheckRule{}},
	}
	srv := newTestServer(p)
	req := httptest.NewRequest("POST", "/report", bytes.NewBufferString("{bad"))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("POST /report bad body = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestServer_NoDefinition_NoEvaluateEndpoint(t *testing.T) {
	// A provider that does NOT implement CheckerDefinitionProvider
	p := &stubProvider{key: "basic"}
	srv := New(p)
	rec := doRequest(srv.Handler(), "POST", "/evaluate", nil, nil)
	// Should 404 or 405 since /evaluate is not registered
	if rec.Code == http.StatusOK {
		t.Error("POST /evaluate should not be available without CheckerDefinitionProvider")
	}
}

// prereqRule implements RulePrecheck, failing when a named option is empty.
type prereqRule struct {
	name   string
	optKey string
	msg    string
}

func (r *prereqRule) Name() string        { return r.name }
func (r *prereqRule) Description() string { return "" }
func (r *prereqRule) Evaluate(ctx context.Context, obs checker.ObservationGetter, opts checker.CheckerOptions) []checker.CheckState {
	return []checker.CheckState{{Status: checker.StatusOK}}
}
func (r *prereqRule) Precheck(ctx context.Context, opts checker.CheckerOptions) error {
	if v, _ := opts[r.optKey].(string); v == "" {
		return errors.New(r.msg)
	}
	return nil
}

// enablerProvider is a minimal ObservationProvider + CheckerDefinitionProvider
// that also implements CheckEnabler, returning whatever isEligibleFn yields.
type enablerProvider struct {
	key          checker.ObservationKey
	definition   *checker.CheckerDefinition
	isEligibleFn func(ctx context.Context, opts checker.CheckerOptions) (bool, string, error)
}

func (p *enablerProvider) Key() checker.ObservationKey { return p.key }
func (p *enablerProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	return map[string]string{"result": "ok"}, nil
}
func (p *enablerProvider) Definition() *checker.CheckerDefinition { return p.definition }
func (p *enablerProvider) IsEligible(ctx context.Context, opts checker.CheckerOptions) (bool, string, error) {
	return p.isEligibleFn(ctx, opts)
}

func TestServer_Precheck_Eligibility(t *testing.T) {
	tests := []struct {
		name       string
		fn         func(ctx context.Context, opts checker.CheckerOptions) (bool, string, error)
		wantNil    bool   // expect Eligible == nil
		wantElig   bool   // value of *Eligible when not nil
		wantReason string // expected EligibilityReason
	}{
		{
			name:     "eligible true",
			fn:       func(context.Context, checker.CheckerOptions) (bool, string, error) { return true, "", nil },
			wantElig: true,
		},
		{
			name: "eligible false with reason",
			fn: func(context.Context, checker.CheckerOptions) (bool, string, error) {
				return false, "not a reverse zone", nil
			},
			wantElig:   false,
			wantReason: "not a reverse zone",
		},
		{
			name: "error fails open",
			fn: func(context.Context, checker.CheckerOptions) (bool, string, error) {
				return false, "", errors.New("lookup timeout")
			},
			wantNil:    true,
			wantReason: "lookup timeout",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &enablerProvider{
				key:          "test",
				definition:   &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
				isEligibleFn: tc.fn,
			}
			srv := New(p)
			defer srv.Close()

			rec := doRequest(srv.Handler(), "POST", "/definition", checker.RulePrecheckRequest{Options: checker.CheckerOptions{}}, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("POST /definition = %d, want %d", rec.Code, http.StatusOK)
			}
			var resp checker.RulePrecheckResponse
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if tc.wantNil {
				if resp.Eligible != nil {
					t.Errorf("Eligible = %v, want nil", *resp.Eligible)
				}
			} else {
				if resp.Eligible == nil {
					t.Fatalf("Eligible = nil, want %v", tc.wantElig)
				}
				if *resp.Eligible != tc.wantElig {
					t.Errorf("Eligible = %v, want %v", *resp.Eligible, tc.wantElig)
				}
			}
			if resp.EligibilityReason != tc.wantReason {
				t.Errorf("EligibilityReason = %q, want %q", resp.EligibilityReason, tc.wantReason)
			}
		})
	}
}

// TestServer_Precheck_NoEnabler verifies that a provider not implementing
// CheckEnabler yields no eligibility fields (Eligible nil, reason empty).
func TestServer_Precheck_NoEnabler(t *testing.T) {
	p := &testProvider{key: "test", definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}}}
	srv := newTestServer(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/definition", checker.RulePrecheckRequest{Options: checker.CheckerOptions{}}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /definition = %d, want %d", rec.Code, http.StatusOK)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("eligible")) {
		t.Errorf("response leaked eligible field for non-enabler provider: %s", rec.Body.String())
	}
	var resp checker.RulePrecheckResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Eligible != nil {
		t.Errorf("Eligible = %v, want nil for non-enabler provider", *resp.Eligible)
	}
}

func TestServer_Precheck(t *testing.T) {
	gated := &prereqRule{name: "gated", optKey: "api_key", msg: "missing API key"}
	open := &dummyRule{name: "open", desc: "no prereq"}
	p := &testProvider{
		key: "test",
		definition: &checker.CheckerDefinition{
			ID:    "test",
			Rules: []checker.CheckRule{gated, open},
		},
	}
	srv := newTestServer(p)
	defer srv.Close()
	handler := srv.Handler()

	// GET /definition stays static — no precheck information surfaces here.
	rec := doRequest(handler, "GET", "/definition", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /definition = %d, want %d", rec.Code, http.StatusOK)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("precheck_failures")) {
		t.Errorf("GET /definition leaked precheck_failures field: %s", rec.Body.String())
	}

	// POST /definition with empty opts: gated rule fails, open rule absent.
	rec = doRequest(handler, "POST", "/definition", checker.RulePrecheckRequest{Options: checker.CheckerOptions{}}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /definition (empty opts) = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.RulePrecheckResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode POST /definition: %v", err)
	}
	if resp.CheckerDefinition == nil {
		t.Fatalf("POST /definition response missing embedded CheckerDefinition")
	}
	if resp.ID != "test" {
		t.Errorf("response ID = %q, want %q", resp.ID, "test")
	}
	if len(resp.RulesInfo) != 2 {
		t.Errorf("response RulesInfo len = %d, want 2", len(resp.RulesInfo))
	}
	if got := resp.PrecheckFailures["gated"]; got != "missing API key" {
		t.Errorf("PrecheckFailures[gated] = %q, want %q", got, "missing API key")
	}
	if _, ok := resp.PrecheckFailures["open"]; ok {
		t.Errorf("PrecheckFailures[open] should be absent (no RulePrecheck impl), got %q", resp.PrecheckFailures["open"])
	}
	if len(resp.PrecheckFailures) != 1 {
		t.Errorf("PrecheckFailures = %v, want exactly 1 entry", resp.PrecheckFailures)
	}

	// POST /definition with sufficient opts: empty failure map.
	rec = doRequest(handler, "POST", "/definition", checker.RulePrecheckRequest{
		Options: checker.CheckerOptions{"api_key": "secret"},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /definition (with opts) = %d, want %d", rec.Code, http.StatusOK)
	}
	resp = checker.RulePrecheckResponse{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode POST /definition: %v", err)
	}
	if resp.CheckerDefinition == nil || resp.ID != "test" {
		t.Errorf("response missing definition: %+v", resp)
	}
	if len(resp.PrecheckFailures) != 0 {
		t.Errorf("PrecheckFailures = %v, want empty when opts satisfy prereqs", resp.PrecheckFailures)
	}
}

// --- observation access from rules (mapObservationGetter) ---

// observationReadingRule reads its own observation through the
// ObservationGetter, the path a real rule uses to reach collected data.
type observationReadingRule struct {
	key checker.ObservationKey
}

func (r *observationReadingRule) Name() string        { return "obs_reader" }
func (r *observationReadingRule) Description() string { return "" }
func (r *observationReadingRule) Evaluate(ctx context.Context, obs checker.ObservationGetter, opts checker.CheckerOptions) []checker.CheckState {
	var payload struct {
		Count int `json:"count"`
	}
	if err := obs.Get(ctx, r.key, &payload); err != nil {
		return []checker.CheckState{{Status: checker.StatusError, Message: err.Error()}}
	}
	return []checker.CheckState{{
		Status:  checker.StatusOK,
		Message: fmt.Sprintf("count=%d", payload.Count),
	}}
}

// TestServer_Evaluate_RuleReadsObservation exercises mapObservationGetter.Get
// on the nominal path: the rule unmarshals the observation the host posted.
func TestServer_Evaluate_RuleReadsObservation(t *testing.T) {
	def := &checker.CheckerDefinition{
		ID:    "test-checker",
		Rules: []checker.CheckRule{&observationReadingRule{key: "test"}},
	}
	srv := New(&testProvider{key: "test", definition: def})
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/evaluate", checker.ExternalEvaluateRequest{
		Observations: map[checker.ObservationKey]json.RawMessage{
			"test": json.RawMessage(`{"count":42}`),
		},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /evaluate = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.ExternalEvaluateResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.States) != 1 {
		t.Fatalf("states = %d, want 1", len(resp.States))
	}
	if resp.States[0].Status != checker.StatusOK || resp.States[0].Message != "count=42" {
		t.Errorf("state = %+v, want StatusOK with message \"count=42\"", resp.States[0])
	}
}

// TestServer_Evaluate_RuleReadsMissingObservation covers the "observation not
// available" error of mapObservationGetter.Get: a rule asking for a key the
// host did not supply gets an error rather than silently seeing zero values.
func TestServer_Evaluate_RuleReadsMissingObservation(t *testing.T) {
	def := &checker.CheckerDefinition{
		ID:    "test-checker",
		Rules: []checker.CheckRule{&observationReadingRule{key: "absent"}},
	}
	srv := New(&testProvider{key: "test", definition: def})
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/evaluate", checker.ExternalEvaluateRequest{
		Observations: map[checker.ObservationKey]json.RawMessage{
			"test": json.RawMessage(`{"count":42}`),
		},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /evaluate = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.ExternalEvaluateResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.States) != 1 {
		t.Fatalf("states = %d, want 1", len(resp.States))
	}
	if resp.States[0].Status != checker.StatusError {
		t.Errorf("state.Status = %v, want %v", resp.States[0].Status, checker.StatusError)
	}
	if !strings.Contains(resp.States[0].Message, "absent") {
		t.Errorf("state.Message = %q, want it to name the missing observation key", resp.States[0].Message)
	}
}

// TestServer_Evaluate_RuleReadsMalformedObservation covers the unmarshal
// failure path of mapObservationGetter.Get.
func TestServer_Evaluate_RuleReadsMalformedObservation(t *testing.T) {
	def := &checker.CheckerDefinition{
		ID:    "test-checker",
		Rules: []checker.CheckRule{&observationReadingRule{key: "test"}},
	}
	srv := New(&testProvider{key: "test", definition: def})
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/evaluate", checker.ExternalEvaluateRequest{
		Observations: map[checker.ObservationKey]json.RawMessage{
			"test": json.RawMessage(`["not","an","object"]`),
		},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /evaluate = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.ExternalEvaluateResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.States) != 1 || resp.States[0].Status != checker.StatusError {
		t.Errorf("states = %+v, want a single StatusError state", resp.States)
	}
}

// TestServer_Evaluate_GetRelatedEmptyWithoutLineage documents that the remote
// /evaluate path exposes no related observations: ExternalEvaluateRequest
// carries no cross-checker lineage, so GetRelated returns an empty slice
// (never an error).
func TestServer_Evaluate_GetRelatedEmptyWithoutLineage(t *testing.T) {
	def := &checker.CheckerDefinition{
		ID:    "test-checker",
		Rules: []checker.CheckRule{&relatedAssertRule{key: "sibling"}},
	}
	srv := New(&testProvider{key: "test", definition: def})
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/evaluate", checker.ExternalEvaluateRequest{
		Observations: map[checker.ObservationKey]json.RawMessage{"test": json.RawMessage(`{}`)},
	}, nil)
	var resp checker.ExternalEvaluateResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.States) != 1 {
		t.Fatalf("states = %d, want 1", len(resp.States))
	}
	if resp.States[0].Message != "no related observation" {
		t.Errorf("state.Message = %q, want \"no related observation\"", resp.States[0].Message)
	}
}

// --- evaluateRules fallbacks ---

// silentRule returns no state at all, which the server must not let through
// as an invisible rule: it substitutes an explicit StatusUnknown state.
type silentRule struct{ name string }

func (r *silentRule) Name() string        { return r.name }
func (r *silentRule) Description() string { return "" }
func (r *silentRule) Evaluate(ctx context.Context, obs checker.ObservationGetter, opts checker.CheckerOptions) []checker.CheckState {
	return nil
}

func TestServer_Evaluate_RuleReturningNoState(t *testing.T) {
	def := &checker.CheckerDefinition{
		ID:    "test-checker",
		Rules: []checker.CheckRule{&silentRule{name: "quiet"}},
	}
	srv := New(&testProvider{key: "test", definition: def})
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/evaluate", checker.ExternalEvaluateRequest{
		Observations: map[checker.ObservationKey]json.RawMessage{"test": json.RawMessage(`{}`)},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /evaluate = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.ExternalEvaluateResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.States) != 1 {
		t.Fatalf("states = %d, want 1 placeholder state", len(resp.States))
	}
	if resp.States[0].Status != checker.StatusUnknown {
		t.Errorf("state.Status = %v, want %v", resp.States[0].Status, checker.StatusUnknown)
	}
	if resp.States[0].RuleName != "quiet" {
		t.Errorf("state.RuleName = %q, want \"quiet\"", resp.States[0].RuleName)
	}
	if !strings.Contains(resp.States[0].Message, "no state") {
		t.Errorf("state.Message = %q, want it to mention the missing state", resp.States[0].Message)
	}
}

// multiStateRule emits one state per subject, the fan-out shape rules use to
// report per-host or per-record findings.
type multiStateRule struct{ name string }

func (r *multiStateRule) Name() string        { return r.name }
func (r *multiStateRule) Description() string { return "" }
func (r *multiStateRule) Evaluate(ctx context.Context, obs checker.ObservationGetter, opts checker.CheckerOptions) []checker.CheckState {
	return []checker.CheckState{
		{Status: checker.StatusOK, Subject: "a.example"},
		{Status: checker.StatusWarn, Subject: "b.example"},
	}
}

// TestServer_Evaluate_MultiStateRule verifies every state of a fan-out rule
// gets stamped with the rule name, not just the first.
func TestServer_Evaluate_MultiStateRule(t *testing.T) {
	def := &checker.CheckerDefinition{
		ID:    "test-checker",
		Rules: []checker.CheckRule{&multiStateRule{name: "fanout"}},
	}
	srv := New(&testProvider{key: "test", definition: def})
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/evaluate", checker.ExternalEvaluateRequest{
		Observations: map[checker.ObservationKey]json.RawMessage{"test": json.RawMessage(`{}`)},
	}, nil)
	var resp checker.ExternalEvaluateResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.States) != 2 {
		t.Fatalf("states = %d, want 2", len(resp.States))
	}
	for i, st := range resp.States {
		if st.RuleName != "fanout" {
			t.Errorf("state[%d].RuleName = %q, want \"fanout\"", i, st.RuleName)
		}
	}
	if resp.States[0].Subject != "a.example" || resp.States[1].Subject != "b.example" {
		t.Errorf("subjects = [%q %q], want [a.example b.example]", resp.States[0].Subject, resp.States[1].Subject)
	}
}

// TestServer_Evaluate_EnabledRulesTrueRunsRule guards the enable map's
// positive form: an explicit true must not be read as "filter everything else
// out" — unlisted rules still run.
func TestServer_Evaluate_EnabledRulesTrueRunsRule(t *testing.T) {
	def := &checker.CheckerDefinition{
		ID: "test-checker",
		Rules: []checker.CheckRule{
			&dummyRule{name: "rule1"},
			&dummyRule{name: "rule2"},
		},
	}
	srv := New(&testProvider{key: "test", definition: def})
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/evaluate", checker.ExternalEvaluateRequest{
		Observations: map[checker.ObservationKey]json.RawMessage{"test": json.RawMessage(`{}`)},
		EnabledRules: map[string]bool{"rule1": true},
	}, nil)
	var resp checker.ExternalEvaluateResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.States) != 2 {
		t.Errorf("states = %d, want 2 (an unlisted rule defaults to enabled)", len(resp.States))
	}
}

// --- discovery entries on /collect ---

// discoveringProvider publishes DiscoveryEntry records derived from the value
// it just collected, the cross-checker handoff the host indexes.
type discoveringProvider struct {
	key       checker.ObservationKey
	def       *checker.CheckerDefinition
	collectFn func(ctx context.Context, opts checker.CheckerOptions) (any, error)
	entries   []checker.DiscoveryEntry
	entriesFn func(data any) ([]checker.DiscoveryEntry, error)
	sawData   any
}

func (p *discoveringProvider) Key() checker.ObservationKey { return p.key }
func (p *discoveringProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	if p.collectFn != nil {
		return p.collectFn(ctx, opts)
	}
	return map[string]string{"result": "ok"}, nil
}
func (p *discoveringProvider) Definition() *checker.CheckerDefinition { return p.def }
func (p *discoveringProvider) DiscoverEntries(data any) ([]checker.DiscoveryEntry, error) {
	p.sawData = data
	if p.entriesFn != nil {
		return p.entriesFn(data)
	}
	return p.entries, nil
}

// TestServer_Collect_PublishesDiscoveryEntries verifies POST /collect harvests
// the provider's discovery entries alongside the observation payload.
func TestServer_Collect_PublishesDiscoveryEntries(t *testing.T) {
	p := &discoveringProvider{
		key: "test",
		def: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
		entries: []checker.DiscoveryEntry{
			{Type: "tls.endpoint", Ref: "ep-1", Payload: json.RawMessage(`{"host":"a.example"}`)},
			{Type: "tls.endpoint", Ref: "ep-2", Payload: json.RawMessage(`{"host":"b.example"}`)},
		},
	}
	srv := New(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/collect", checker.ExternalCollectRequest{Key: "test"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /collect = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.ExternalCollectResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(resp.Entries))
	}
	if resp.Entries[0].Ref != "ep-1" || resp.Entries[1].Ref != "ep-2" {
		t.Errorf("entry refs = [%q %q], want [ep-1 ep-2]", resp.Entries[0].Ref, resp.Entries[1].Ref)
	}
	if string(resp.Entries[0].Payload) != `{"host":"a.example"}` {
		t.Errorf("entry payload = %s, want the producer's opaque bytes verbatim", resp.Entries[0].Payload)
	}
	if resp.Data == nil {
		t.Error("Data is nil; entries must not replace the observation payload")
	}
}

// TestServer_Collect_DiscoverEntriesSeesNativeValue documents the contract
// that DiscoverEntries receives the Go value returned by Collect, not a
// re-parsed JSON representation of it.
func TestServer_Collect_DiscoverEntriesSeesNativeValue(t *testing.T) {
	type payload struct {
		Hosts []string `json:"hosts"`
	}
	native := payload{Hosts: []string{"a.example"}}
	p := &discoveringProvider{
		key: "test",
		def: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
		collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
			return native, nil
		},
	}
	srv := New(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/collect", checker.ExternalCollectRequest{Key: "test"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /collect = %d, want %d", rec.Code, http.StatusOK)
	}
	got, ok := p.sawData.(payload)
	if !ok {
		t.Fatalf("DiscoverEntries saw %T, want the native %T returned by Collect", p.sawData, native)
	}
	if len(got.Hosts) != 1 || got.Hosts[0] != "a.example" {
		t.Errorf("DiscoverEntries saw %+v, want %+v", got, native)
	}
}

// TestServer_Collect_DiscoverEntriesError verifies a failing DiscoverEntries
// degrades gracefully: the observation is still returned, only the entries
// are dropped. Losing discovery must not lose the collection.
func TestServer_Collect_DiscoverEntriesError(t *testing.T) {
	p := &discoveringProvider{
		key: "test",
		def: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
		entriesFn: func(data any) ([]checker.DiscoveryEntry, error) {
			return nil, errors.New("cannot derive entries")
		},
	}
	srv := New(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/collect", checker.ExternalCollectRequest{Key: "test"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /collect = %d, want %d (entry failure must not fail the collect)", rec.Code, http.StatusOK)
	}
	var resp checker.ExternalCollectResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if len(resp.Entries) != 0 {
		t.Errorf("entries = %+v, want none after DiscoverEntries failed", resp.Entries)
	}
	if resp.Error != "" {
		t.Errorf("Error = %q, want empty (the observation itself succeeded)", resp.Error)
	}
	if resp.Data == nil {
		t.Error("Data is nil, want the observation payload despite the entry failure")
	}
}

// TestServer_Collect_NoDiscoveryPublisher verifies a plain provider yields no
// entries field at all.
func TestServer_Collect_NoDiscoveryPublisher(t *testing.T) {
	p := &testProvider{key: "test", definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}}}
	srv := newTestServer(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/collect", checker.ExternalCollectRequest{Key: "test"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /collect = %d, want %d", rec.Code, http.StatusOK)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("entries")) {
		t.Errorf("response leaked an entries field for a non-publisher provider: %s", rec.Body.String())
	}
}

// TestServer_Collect_UnmarshalableResult covers the marshal failure branch:
// a provider returning a value JSON cannot represent yields a 500 with a
// diagnostic, not a panic or a truncated 200.
func TestServer_Collect_UnmarshalableResult(t *testing.T) {
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
		collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
			return make(chan int), nil
		},
	}
	srv := newTestServer(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/collect", checker.ExternalCollectRequest{Key: "test"}, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("POST /collect = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	var resp checker.ExternalCollectResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if !strings.Contains(resp.Error, "marshal") {
		t.Errorf("Error = %q, want it to mention the marshal failure", resp.Error)
	}
}

// TestServer_Collect_ThreadsEnabledRules verifies the host's enable map
// reaches the provider through the request context, so Collect can skip
// optional work for disabled rules.
func TestServer_Collect_ThreadsEnabledRules(t *testing.T) {
	var sawExpensive, sawCheap bool
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
		collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
			sawExpensive = checker.RuleEnabled(ctx, "expensive")
			sawCheap = checker.RuleEnabled(ctx, "cheap")
			return map[string]string{"ok": "1"}, nil
		},
	}
	srv := newTestServer(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/collect", checker.ExternalCollectRequest{
		Key:          "test",
		EnabledRules: map[string]bool{"expensive": false},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /collect = %d, want %d", rec.Code, http.StatusOK)
	}
	if sawExpensive {
		t.Error("RuleEnabled(expensive) = true inside Collect, want false")
	}
	if !sawCheap {
		t.Error("RuleEnabled(cheap) = false inside Collect, want true (unlisted rules default to enabled)")
	}
}

// --- /report negotiation and error paths ---

// htmlOnlyProvider implements CheckerHTMLReporter but not
// CheckerMetricsReporter.
type htmlOnlyProvider struct {
	key    checker.ObservationKey
	def    *checker.CheckerDefinition
	htmlFn func(ctx checker.ReportContext) (string, error)
}

func (p *htmlOnlyProvider) Key() checker.ObservationKey { return p.key }
func (p *htmlOnlyProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	return map[string]string{"ok": "1"}, nil
}
func (p *htmlOnlyProvider) Definition() *checker.CheckerDefinition { return p.def }
func (p *htmlOnlyProvider) GetHTMLReport(ctx checker.ReportContext) (string, error) {
	if p.htmlFn != nil {
		return p.htmlFn(ctx)
	}
	return "<p>html</p>", nil
}

// metricsOnlyProvider implements CheckerMetricsReporter but not
// CheckerHTMLReporter.
type metricsOnlyProvider struct {
	key       checker.ObservationKey
	def       *checker.CheckerDefinition
	metricsFn func(ctx checker.ReportContext, at time.Time) ([]checker.CheckMetric, error)
}

func (p *metricsOnlyProvider) Key() checker.ObservationKey { return p.key }
func (p *metricsOnlyProvider) Collect(ctx context.Context, opts checker.CheckerOptions) (any, error) {
	return map[string]string{"ok": "1"}, nil
}
func (p *metricsOnlyProvider) Definition() *checker.CheckerDefinition { return p.def }
func (p *metricsOnlyProvider) ExtractMetrics(ctx checker.ReportContext, at time.Time) ([]checker.CheckMetric, error) {
	if p.metricsFn != nil {
		return p.metricsFn(ctx, at)
	}
	return []checker.CheckMetric{{Name: "m1", Value: 1, Timestamp: at}}, nil
}

// TestServer_Report_MetricsOnlyProvider_Registered covers the fallback
// registration branch in New: a provider exposing only metrics still gets a
// /report endpoint.
func TestServer_Report_MetricsOnlyProvider_Registered(t *testing.T) {
	p := &metricsOnlyProvider{
		key: "test",
		def: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
	}
	srv := New(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/report", checker.ExternalReportRequest{
		Key: "test", Data: json.RawMessage(`{}`),
	}, map[string]string{"Accept": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /report on a metrics-only provider = %d, want %d", rec.Code, http.StatusOK)
	}
	var metrics []checker.CheckMetric
	json.NewDecoder(rec.Body).Decode(&metrics)
	if len(metrics) != 1 {
		t.Errorf("metrics = %d, want 1", len(metrics))
	}
}

// TestServer_Report_HTMLUnsupported verifies a metrics-only provider answers
// 501 rather than silently returning JSON when HTML is requested.
func TestServer_Report_HTMLUnsupported(t *testing.T) {
	p := &metricsOnlyProvider{
		key: "test",
		def: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
	}
	srv := New(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/report", checker.ExternalReportRequest{
		Key: "test", Data: json.RawMessage(`{}`),
	}, map[string]string{"Accept": "text/html"})
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("POST /report (html) = %d, want %d", rec.Code, http.StatusNotImplemented)
	}
	if !strings.Contains(rec.Body.String(), "HTML") {
		t.Errorf("body = %q, want it to name the unsupported HTML report", rec.Body.String())
	}
}

// TestServer_Report_MetricsUnsupported is the mirror case: an HTML-only
// provider must not be asked for metrics.
func TestServer_Report_MetricsUnsupported(t *testing.T) {
	p := &htmlOnlyProvider{
		key: "test",
		def: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
	}
	srv := New(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/report", checker.ExternalReportRequest{
		Key: "test", Data: json.RawMessage(`{}`),
	}, map[string]string{"Accept": "application/json"})
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("POST /report (metrics) = %d, want %d", rec.Code, http.StatusNotImplemented)
	}
	if !strings.Contains(rec.Body.String(), "metrics") {
		t.Errorf("body = %q, want it to name the unsupported metrics report", rec.Body.String())
	}
}

// TestServer_Report_NoAcceptHeaderDefaultsToMetrics pins the content
// negotiation default: only an explicit text/html Accept selects HTML.
func TestServer_Report_NoAcceptHeaderDefaultsToMetrics(t *testing.T) {
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
	}
	srv := newTestServer(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/report", checker.ExternalReportRequest{
		Key: "test", Data: json.RawMessage(`{}`),
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /report without Accept = %d, want %d", rec.Code, http.StatusOK)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

// TestServer_Report_HTMLReporterError covers the 500 path when the provider's
// HTML rendering fails.
func TestServer_Report_HTMLReporterError(t *testing.T) {
	p := &htmlOnlyProvider{
		key: "test",
		def: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
		htmlFn: func(ctx checker.ReportContext) (string, error) {
			return "", errors.New("template exploded")
		},
	}
	srv := New(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/report", checker.ExternalReportRequest{
		Key: "test", Data: json.RawMessage(`{}`),
	}, map[string]string{"Accept": "text/html"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("POST /report = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	if !strings.Contains(rec.Body.String(), "template exploded") {
		t.Errorf("body = %q, want it to surface the reporter error", rec.Body.String())
	}
}

// TestServer_Report_MetricsReporterError covers the 500 path when metric
// extraction fails, and verifies the error is reported as JSON.
func TestServer_Report_MetricsReporterError(t *testing.T) {
	p := &metricsOnlyProvider{
		key: "test",
		def: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
		metricsFn: func(ctx checker.ReportContext, at time.Time) ([]checker.CheckMetric, error) {
			return nil, errors.New("no data points")
		},
	}
	srv := New(p)
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/report", checker.ExternalReportRequest{
		Key: "test", Data: json.RawMessage(`{}`),
	}, map[string]string{"Accept": "application/json"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("POST /report = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("metrics errors must stay JSON, decode failed: %v", err)
	}
	if !strings.Contains(body["error"], "no data points") {
		t.Errorf("error = %q, want it to surface the reporter error", body["error"])
	}
}

// TestServer_Report_NotRegisteredWithoutReporter verifies /report is absent
// when the provider implements neither reporter interface.
func TestServer_Report_NotRegisteredWithoutReporter(t *testing.T) {
	srv := New(&stubProvider{key: "basic"})
	defer srv.Close()

	rec := doRequest(srv.Handler(), "POST", "/report", checker.ExternalReportRequest{Key: "basic"}, nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("POST /report without any reporter = %d, want 404", rec.Code)
	}
}

// --- /definition precheck edge cases ---

func TestServer_Precheck_BadBody(t *testing.T) {
	p := &testProvider{key: "test", definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}}}
	srv := newTestServer(p)
	defer srv.Close()

	req := httptest.NewRequest("POST", "/definition", bytes.NewBufferString("{bad"))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("POST /definition bad body = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

// TestServer_Precheck_EmptyBody verifies the documented tolerance for a
// bodyless POST /definition: it behaves like a precheck against empty options
// rather than 400ing.
func TestServer_Precheck_EmptyBody(t *testing.T) {
	gated := &prereqRule{name: "gated", optKey: "api_key", msg: "missing API key"}
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{gated}},
	}
	srv := newTestServer(p)
	defer srv.Close()

	req := httptest.NewRequest("POST", "/definition", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /definition without body = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp checker.RulePrecheckResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.PrecheckFailures["gated"] != "missing API key" {
		t.Errorf("PrecheckFailures = %v, want the gated rule to fail on empty options", resp.PrecheckFailures)
	}
}

// --- auxiliary route registration ---

func TestServer_Handle_CustomRoute(t *testing.T) {
	p := &testProvider{key: "test", definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}}}
	srv := newTestServer(p)
	defer srv.Close()

	srv.Handle("GET /custom", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		w.Write([]byte("brewed"))
	}))
	srv.HandleFunc("GET /custom-func", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("func"))
	})

	handler := srv.Handler()

	rec := doRequest(handler, "GET", "/custom", nil, nil)
	if rec.Code != http.StatusTeapot || rec.Body.String() != "brewed" {
		t.Errorf("GET /custom = %d %q, want 418 \"brewed\"", rec.Code, rec.Body.String())
	}

	rec = doRequest(handler, "GET", "/custom-func", nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "func" {
		t.Errorf("GET /custom-func = %d %q, want 200 \"func\"", rec.Code, rec.Body.String())
	}

	// Custom routes are documented as NOT tracked by TrackWork.
	rec = doRequest(handler, "GET", "/health", nil, nil)
	var health checker.HealthResponse
	json.NewDecoder(rec.Body).Decode(&health)
	if health.TotalRequests != 0 {
		t.Errorf("TotalRequests = %d after two custom-route calls, want 0 (custom routes are untracked)", health.TotalRequests)
	}
}

// TestServer_TrackWork_OptsCustomRouteIn verifies the documented escape hatch:
// wrapping a custom handler in TrackWork makes it count toward /health load.
func TestServer_TrackWork_OptsCustomRouteIn(t *testing.T) {
	p := &testProvider{key: "test", definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}}}
	srv := newTestServer(p)
	defer srv.Close()

	srv.Handle("GET /tracked", srv.TrackWork(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})))

	handler := srv.Handler()
	doRequest(handler, "GET", "/tracked", nil, nil)
	doRequest(handler, "GET", "/tracked", nil, nil)

	rec := doRequest(handler, "GET", "/health", nil, nil)
	var health checker.HealthResponse
	json.NewDecoder(rec.Body).Decode(&health)
	if health.TotalRequests != 2 {
		t.Errorf("TotalRequests = %d, want 2", health.TotalRequests)
	}
	if health.InFlight != 0 {
		t.Errorf("InFlight = %d after the calls returned, want 0", health.InFlight)
	}
}

// --- background load sampler ---

// TestServer_Sampler_UpdatesLoadAvg exercises the sampler goroutine end to
// end: TestUpdateLoadAvg covers the math, this covers the wiring between the
// ticker, inFlight, and the atomics /health reads.
func TestServer_Sampler_UpdatesLoadAvg(t *testing.T) {
	orig := loadSampleInterval
	loadSampleInterval = time.Millisecond
	defer func() { loadSampleInterval = orig }()

	release := make(chan struct{})
	var collectEntered sync.WaitGroup
	collectEntered.Add(1)
	p := &testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
		collectFn: func(ctx context.Context, opts checker.CheckerOptions) (any, error) {
			collectEntered.Done()
			<-release
			return map[string]string{"ok": "1"}, nil
		},
	}
	srv := New(p)
	defer srv.Close()
	handler := srv.Handler()

	var clientDone sync.WaitGroup
	clientDone.Add(1)
	go func() {
		defer clientDone.Done()
		doRequest(handler, "POST", "/collect", checker.ExternalCollectRequest{Key: "test"}, nil)
	}()
	collectEntered.Wait()

	// With one request pinned in flight, the EWMAs must climb above zero.
	deadline := time.Now().Add(5 * time.Second)
	var load [3]float64
	for time.Now().Before(deadline) {
		rec := doRequest(handler, "GET", "/health", nil, nil)
		var health checker.HealthResponse
		json.NewDecoder(rec.Body).Decode(&health)
		load = health.LoadAvg
		if load[0] > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	clientDone.Wait()

	if load[0] <= 0 {
		t.Fatalf("LoadAvg = %v after sustained in-flight work, want a positive 1-minute average", load)
	}
	// The 1-minute window reacts fastest, so it must lead the longer ones.
	if !(load[0] >= load[1] && load[1] >= load[2]) {
		t.Errorf("LoadAvg = %v, want load[0] >= load[1] >= load[2]", load)
	}
}

// TestServer_Close_StopsSampler verifies Close actually joins the sampler
// goroutine rather than merely cancelling its context.
func TestServer_Close_StopsSampler(t *testing.T) {
	orig := loadSampleInterval
	loadSampleInterval = time.Millisecond
	defer func() { loadSampleInterval = orig }()

	srv := New(&stubProvider{key: "test"})
	done := make(chan struct{})
	go func() {
		srv.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not join the sampler goroutine")
	}
	select {
	case <-srv.samplerDone:
	default:
		t.Error("samplerDone is still open after Close returned")
	}
}

// --- ListenAndServe ---

// freeAddr returns a loopback address that was free at the time of the call.
// Inherently racy in principle, but adequate on a test machine.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a free port: %v", err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

// waitForHealth blocks until /health on addr answers, or the test fails.
func waitForHealth(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + addr + "/health")
		if err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("server on %s never became healthy", addr)
}

// TestServer_ListenAndServe_GracefulShutdown drives the real listener and the
// SIGTERM path: ListenAndServe must serve requests, then return nil once the
// signal triggers a clean shutdown, with the sampler stopped on the way out.
func TestServer_ListenAndServe_GracefulShutdown(t *testing.T) {
	addr := freeAddr(t)
	srv := New(&testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
	})
	defer srv.Close() // no-op once ListenAndServe has closed it

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe(addr) }()

	waitForHealth(t, addr)

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("ListenAndServe returned %v, want nil after a graceful shutdown", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("ListenAndServe did not return after SIGTERM")
	}

	// The listener must be closed: a fresh request has to fail.
	if resp, err := http.Get("http://" + addr + "/health"); err == nil {
		resp.Body.Close()
		t.Error("server still accepting connections after shutdown")
	}

	// Close must have joined the sampler before returning.
	select {
	case <-srv.samplerDone:
	default:
		t.Error("sampler still running after ListenAndServe returned")
	}
}

// TestServer_ListenAndServe_BindError verifies a failure to bind is surfaced
// to the caller rather than swallowed, and that the sampler is stopped anyway.
func TestServer_ListenAndServe_BindError(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy a port: %v", err)
	}
	defer busy.Close()

	srv := New(&stubProvider{key: "test"})
	defer srv.Close()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe(busy.Addr().String()) }()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("ListenAndServe on a busy address = nil, want an error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ListenAndServe did not return on a bind failure")
	}

	select {
	case <-srv.samplerDone:
	default:
		t.Error("sampler still running after ListenAndServe failed to bind")
	}
}

// healthcheckChildEnv, when set, makes the test binary act as the
// scratch-image probe subprocess instead of running assertions.
const healthcheckChildEnv = "SDK_HEALTHCHECK_CHILD_ADDR"

// TestServer_ListenAndServe_HealthcheckMode covers the -healthcheck branch,
// which ends in os.Exit and therefore has to run in a subprocess. The parent
// hosts a real server; the child probes it (expected exit 0) and then probes
// a dead address (expected exit 1).
func TestServer_ListenAndServe_HealthcheckMode(t *testing.T) {
	if addr := os.Getenv(healthcheckChildEnv); addr != "" {
		// Child role: -healthcheck is set on the command line, so
		// ListenAndServe probes addr and exits instead of serving.
		srv := New(&stubProvider{key: "probe"})
		srv.ListenAndServe(addr)
		return // unreachable: ListenAndServe exited the process
	}

	target := httptest.NewServer(New(&testProvider{
		key:        "test",
		definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}},
	}).Handler())
	defer target.Close()

	runChild := func(addr string) error {
		cmd := exec.Command(os.Args[0],
			"-test.run=^TestServer_ListenAndServe_HealthcheckMode$",
			"-healthcheck",
		)
		cmd.Env = append(os.Environ(), healthcheckChildEnv+"="+addr)
		return cmd.Run()
	}

	t.Run("healthy exits 0", func(t *testing.T) {
		if err := runChild(target.Listener.Addr().String()); err != nil {
			t.Errorf("probe against a live server = %v, want exit 0", err)
		}
	})

	t.Run("unreachable exits 1", func(t *testing.T) {
		dead := freeAddr(t)
		err := runChild(dead)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("probe against a dead address = %v, want a non-zero exit", err)
		}
		if code := exitErr.ExitCode(); code != 1 {
			t.Errorf("probe exit code = %d, want 1", code)
		}
	})
}

func TestServer_Evaluate_BadBody(t *testing.T) {
	p := &testProvider{key: "test", definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}}}
	srv := newTestServer(p)
	defer srv.Close()

	req := httptest.NewRequest("POST", "/evaluate", bytes.NewBufferString("{bad"))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /evaluate bad body = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	var resp checker.ExternalEvaluateResponse
	json.NewDecoder(rec.Body).Decode(&resp)
	if resp.Error == "" {
		t.Error("expected an error message in the response body")
	}
	if resp.States != nil {
		t.Errorf("States = %+v, want nil on a rejected request", resp.States)
	}
}

// TestServer_BodySizeLimit verifies oversized POST bodies are rejected rather
// than buffered: the limit reader truncates, which makes the JSON invalid.
func TestServer_BodySizeLimit(t *testing.T) {
	p := &testProvider{key: "test", definition: &checker.CheckerDefinition{ID: "test", Rules: []checker.CheckRule{}}}
	srv := newTestServer(p)
	defer srv.Close()

	var buf bytes.Buffer
	buf.WriteString(`{"options":{"padding":"`)
	buf.WriteString(strings.Repeat("x", maxRequestBodySize+1024))
	buf.WriteString(`"}}`)

	for _, path := range []string{"/collect", "/evaluate", "/report", "/definition"} {
		req := httptest.NewRequest("POST", path, bytes.NewReader(buf.Bytes()))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s with an oversized body = %d, want %d", path, rec.Code, http.StatusBadRequest)
		}
	}
}
