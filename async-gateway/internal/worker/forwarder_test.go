package worker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"banana-async-gateway/internal/config"
	"banana-async-gateway/internal/domain"
	"banana-async-gateway/internal/parenttask"
	"banana-async-gateway/internal/security"
)

const forwarderTestKeyBase64 = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

func TestForwarderPreservesPathQueryBodyAndAuthorization(t *testing.T) {
	t.Parallel()

	var (
		gotPath            string
		gotQuery           string
		gotAuth            string
		gotContentEncoding string
		gotBody            string
		dispatched         atomic.Bool
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !dispatched.Load() {
			t.Error("network write started before the dispatch marker was durable")
		}
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		gotContentEncoding = r.Header.Get("Content-Encoding")
		bodyBytes, _ := io.ReadAll(r.Body)
		gotBody = string(bodyBytes)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"responseId":"resp-1","modelVersion":"gemini-3-pro-image-preview","usageMetadata":{"totalTokenCount":12},"candidates":[{"finishReason":"STOP","content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"https://example.com/final.png"}}]}}]}`))
	}))
	defer server.Close()

	forwarder := newForwarderForTest(t, server.URL)
	task, payload := makeForwardFixture(t)

	outcome, err := forwarder.Forward(context.Background(), task, payload, func(context.Context) error {
		dispatched.Store(true)
		return nil
	})
	if err != nil {
		t.Fatalf("Forward() error = %v", err)
	}
	if !dispatched.Load() {
		t.Fatalf("expected onDispatched callback")
	}
	if outcome.ErrorCode != "" || outcome.TransportUncertain {
		t.Fatalf("unexpected forward outcome = %#v", outcome)
	}
	if gotPath != task.RequestPath || gotQuery != task.RequestQuery {
		t.Fatalf("path/query mismatch got=%s?%s want=%s?%s", gotPath, gotQuery, task.RequestPath, task.RequestQuery)
	}
	if gotAuth != "Bearer sk-live" {
		t.Fatalf("Authorization = %q, want %q", gotAuth, "Bearer sk-live")
	}
	if gotContentEncoding != "" {
		t.Fatalf("Content-Encoding = %q, want empty", gotContentEncoding)
	}
	if gotBody != string(payload.RequestBodyJSON) {
		t.Fatalf("body mismatch got=%s want=%s", gotBody, string(payload.RequestBodyJSON))
	}
	if outcome.Summary == nil || len(outcome.Summary.ImageURLs) != 1 {
		t.Fatalf("expected success summary, got %#v", outcome.Summary)
	}
}

func TestForwarderStopsBeforeNetworkWhenMarkerFails(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer server.Close()
	task, payload := makeForwardFixture(t)
	_, err := newForwarderForTest(t, server.URL).Forward(context.Background(), task, payload, func(context.Context) error {
		return context.DeadlineExceeded
	})
	if err == nil || calls.Load() != 0 {
		t.Fatalf("marker failure: err=%v upstream calls=%d", err, calls.Load())
	}
}

func TestForwarderPreservesTrustedForwardHeaders(t *testing.T) {
	t.Parallel()

	var (
		gotForwardedFor   string
		gotRealIP         string
		gotForwardedProto string
		gotForwarded      string
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotForwardedFor = r.Header.Get("X-Forwarded-For")
		gotRealIP = r.Header.Get("X-Real-IP")
		gotForwardedProto = r.Header.Get("X-Forwarded-Proto")
		gotForwarded = r.Header.Get("Forwarded")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"finishReason":"STOP","content":{"parts":[{"inlineData":{"data":"https://example.com/final.png","mimeType":"image/png"}}]}}]}`))
	}))
	defer server.Close()

	forwarder := newForwarderForTest(t, server.URL)
	task, payload := makeForwardFixture(t)
	payload.ForwardHeaders["X-Forwarded-For"] = "203.0.113.10, 10.0.0.2"
	payload.ForwardHeaders["X-Real-IP"] = "203.0.113.10"
	payload.ForwardHeaders["X-Forwarded-Proto"] = "https"
	payload.ForwardHeaders["Forwarded"] = `for=203.0.113.10;proto=https;host=async.example.com`

	outcome, err := forwarder.Forward(context.Background(), task, payload, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("Forward() error = %v", err)
	}
	if outcome.ErrorCode != "" || outcome.Summary == nil {
		t.Fatalf("unexpected outcome = %#v", outcome)
	}
	if gotForwardedFor != "203.0.113.10, 10.0.0.2" {
		t.Fatalf("X-Forwarded-For = %q", gotForwardedFor)
	}
	if gotRealIP != "203.0.113.10" {
		t.Fatalf("X-Real-IP = %q", gotRealIP)
	}
	if gotForwardedProto != "https" {
		t.Fatalf("X-Forwarded-Proto = %q", gotForwardedProto)
	}
	if gotForwarded != `for=203.0.113.10;proto=https;host=async.example.com` {
		t.Fatalf("Forwarded = %q", gotForwarded)
	}
}

func TestForwarderClassifiesHTTPStatusCodes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		status        int
		wantCode      string
		wantUncertain bool
	}{
		{name: "401", status: http.StatusUnauthorized, wantCode: "auth_failed"},
		{name: "403", status: http.StatusForbidden, wantCode: "auth_failed"},
		{name: "402", status: http.StatusPaymentRequired, wantCode: "insufficient_balance"},
		{name: "429", status: http.StatusTooManyRequests, wantCode: "upstream_rate_limited"},
		{name: "500", status: http.StatusInternalServerError, wantCode: "upstream_error"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "upstream failed", tc.status)
			}))
			defer server.Close()

			forwarder := newForwarderForTest(t, server.URL)
			task, payload := makeForwardFixture(t)

			outcome, err := forwarder.Forward(context.Background(), task, payload, func(context.Context) error { return nil })
			if err != nil {
				t.Fatalf("Forward() error = %v", err)
			}
			if outcome.ErrorCode != tc.wantCode || outcome.TransportUncertain != tc.wantUncertain {
				t.Fatalf("unexpected outcome = %#v", outcome)
			}
		})
	}
}

func TestForwarderMarksTransportUncertainWhenConnectionDropsAfterDispatch(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatalf("response writer is not hijackable")
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Fatalf("Hijack() error = %v", err)
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n{\"candidates\":[")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer server.Close()

	forwarder := newForwarderForTest(t, server.URL)
	task, payload := makeForwardFixture(t)

	outcome, err := forwarder.Forward(context.Background(), task, payload, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("Forward() error = %v", err)
	}
	if !outcome.TransportUncertain || outcome.ErrorCode != "upstream_transport_uncertain" {
		t.Fatalf("unexpected outcome = %#v", outcome)
	}
}

func TestForwarderFailsSingle408WithoutRetry(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "timeout", http.StatusRequestTimeout)
	}))
	defer server.Close()

	forwarder := newForwarderForTest(t, server.URL)
	task, payload := makeForwardFixture(t)

	outcome, err := forwarder.Forward(context.Background(), task, payload, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("Forward() error = %v", err)
	}
	if calls.Load() != 1 || outcome.ErrorCode != "upstream_timeout" {
		t.Fatalf("unexpected timeout outcome calls=%d outcome=%#v", calls.Load(), outcome)
	}
}

func newForwarderForTest(t *testing.T, baseURL string) *Forwarder {
	t.Helper()

	key, err := security.ParseEncryptionKey(forwarderTestKeyBase64)
	if err != nil {
		t.Fatalf("ParseEncryptionKey() error = %v", err)
	}

	return &Forwarder{
		baseURL:        baseURL,
		client:         &http.Client{Timeout: 5 * time.Second},
		encryptionKey:  key,
		requestTimeout: 5 * time.Second,
	}
}

func TestManagedForwarderKeepsSingle502Uncertain(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != parenttask.GrantAuthorization || r.Header.Get("X-Banana-Signature") == "" {
			t.Error("missing signed service dispatch")
		}
		raw, _ := io.ReadAll(r.Body)
		if string(raw) != "{\"a\":1,\"b\":2}" {
			t.Errorf("noncanonical JSONB body %s", raw)
		}
		http.Error(w, "accepted but unavailable", 502)
	}))
	defer server.Close()
	f, task, p := makeManagedForwardFixture(t, server.URL)
	p.RequestBodyJSON = []byte("{\"b\":2, \"a\":1}")
	out, err := f.Forward(context.Background(), task, p, func(context.Context) error { return nil })
	if err != nil || !out.TransportUncertain || calls.Load() != 1 {
		t.Fatalf("err=%v out=%v calls=%d", err, out, calls.Load())
	}
}

func TestManagedForwarderCancelsGrantWhenRequestWasNotWritten(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cancelStatus  int
		wantCode      string
		wantUncertain bool
	}{
		{"confirmed cancellation", http.StatusOK, "upstream_error", false},
		{"unconfirmed cancellation", http.StatusServiceUnavailable, "upstream_transport_uncertain", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cancelCalls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/internal/parent-task" || r.Header.Get("X-Banana-Task-ID") != "task-1" {
					t.Errorf("unexpected request: path=%s task=%s", r.URL.Path, r.Header.Get("X-Banana-Task-ID"))
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || !strings.Contains(string(body), `"action":"cancel"`) {
					t.Errorf("expected cancellation request, body=%s err=%v", body, err)
				}
				cancelCalls.Add(1)
				if tc.cancelStatus != http.StatusOK {
					w.WriteHeader(tc.cancelStatus)
					return
				}
				io.WriteString(w, `{"success":true,"data":{"kind":"managed","token_id":3,"version":1,"state":"cancelled"}}`)
			}))
			defer api.Close()
			f, task, payload := makeManagedForwardFixture(t, api.URL)
			f.client.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("dial failed")
			})

			out, err := f.Forward(context.Background(), task, payload, func(context.Context) error { return nil })
			if err != nil || out.ErrorCode != tc.wantCode || out.TransportUncertain != tc.wantUncertain || cancelCalls.Load() != 1 {
				t.Fatalf("out=%+v err=%v cancel calls=%d", out, err, cancelCalls.Load())
			}
		})
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestManagedForwarderDistinguishesMissingImagesFromUnknownResults(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol domain.RequestProtocol
		body     string
		message  string
	}{
		{"safety", domain.RequestProtocolGeminiGenerateContent, `{"candidates":[{"finishReason":"IMAGE_SAFETY","content":{"parts":[{"text":"blocked by safety policy"}]}}]}`, "blocked by safety policy"},
		{"blocked prompt", domain.RequestProtocolGeminiGenerateContent, `{"promptFeedback":{"blockReason":"SAFETY"}}`, noImageMessage},
		{"empty parts", domain.RequestProtocolGeminiGenerateContent, `{"candidates":[{"finishReason":"STOP","content":{"parts":[]}}]}`, noImageMessage},
		{"empty images", domain.RequestProtocolOpenAIImageGeneration, `{"data":[]}`, noImageMessage},
		{"truncated", domain.RequestProtocolGeminiGenerateContent, `{"candidates":[`, ""},
		{"invalid data", domain.RequestProtocolOpenAIImageGeneration, `{"data":"invalid"}`, ""},
		{"unrecognized", domain.RequestProtocolGeminiGenerateContent, `{"error":"unavailable"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				io.WriteString(w, tc.body)
			}))
			defer api.Close()
			f, task, payload := makeManagedForwardFixture(t, api.URL)
			task.RequestProtocol = tc.protocol
			out, err := f.Forward(context.Background(), task, payload, func(context.Context) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if tc.message == "" {
				if !out.TransportUncertain || out.ErrorCode != "upstream_transport_uncertain" {
					t.Fatalf("expected uncertain, got %+v", out)
				}
			} else if out.TransportUncertain || out.ErrorCode != "upstream_error" || out.ErrorMessage != tc.message {
				t.Fatalf("expected failure %q, got %+v", tc.message, out)
			}
		})
	}
}

func TestManagedPreDispatchRejectionsRequireUnconsumedGrant(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		cancellable bool
		checks      int32
		want        string
	}{
		{"balance", 402, true, 1, "insufficient_balance"},
		{"price-or-expiry", 409, true, 1, "grant_denied"},
		{"consumed", 409, false, 1, "upstream_transport_uncertain"},
		{"unverified", 402, false, 1, "upstream_transport_uncertain"},
		{"provider-payment", 402, false, 0, "upstream_error"},
		{"provider-conflict", 409, false, 0, "upstream_error"},
		{"provider-timeout", 408, false, 0, "upstream_transport_uncertain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var forwards, checks atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/internal/parent-task" {
					checks.Add(1)
					body, err := io.ReadAll(r.Body)
					if err != nil || !strings.Contains(string(body), `"action":"cancel"`) || r.Header.Get("X-Banana-Task-ID") != "task-1" || r.Header.Get("X-Banana-Signature") == "" {
						t.Error("missing signed cancellation check on original task")
					}
					if tc.cancellable {
						io.WriteString(w, `{"success":true,"data":{"kind":"managed","token_id":3,"version":1,"state":"cancelled"}}`)
					} else if tc.status == 409 {
						w.WriteHeader(403)
						io.WriteString(w, `{"success":false,"code":"grant_denied"}`)
					} else {
						w.WriteHeader(503)
					}
					return
				}
				forwards.Add(1)
				if tc.checks != 0 {
					w.Header().Set("X-Banana-Result", "rejected")
				}
				http.Error(w, "local rejection", tc.status)
			}))
			defer api.Close()
			f, task, payload := makeManagedForwardFixture(t, api.URL)
			out, err := f.Forward(context.Background(), task, payload, func(context.Context) error { return nil })
			if err != nil || out.TransportUncertain != (tc.want == "upstream_transport_uncertain") || out.ErrorCode != tc.want || forwards.Load() != 1 || checks.Load() != tc.checks {
				t.Fatalf("out=%+v err=%v forwards=%d checks=%d", out, err, forwards.Load(), checks.Load())
			}
		})
	}
}

func makeManagedForwardFixture(t *testing.T, baseURL string) (*Forwarder, *domain.Task, *domain.TaskPayload) {
	t.Helper()
	f, err := NewForwarder(config.Config{
		NewAPIBaseURL: baseURL, ManagedTasksEnabled: true,
		NewAPITaskSecret: strings.Repeat("x", 32), TaskPayloadEncryptionKey: forwarderTestKeyBase64,
	})
	if err != nil {
		t.Fatal(err)
	}
	task, payload := makeForwardFixture(t)
	task.OwnerHash = "parent:example"
	payload.ExpiresAt = time.Now().Add(time.Hour)
	payload.AuthorizationCrypt, err = security.EncryptAuthorization(parenttask.GrantAuthorization, f.encryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	return f, task, payload
}

func makeForwardFixture(t *testing.T) (*domain.Task, *domain.TaskPayload) {
	t.Helper()

	key, err := security.ParseEncryptionKey(forwarderTestKeyBase64)
	if err != nil {
		t.Fatalf("ParseEncryptionKey() error = %v", err)
	}
	authCiphertext, err := security.EncryptAuthorization("Bearer sk-live", key)
	if err != nil {
		t.Fatalf("EncryptAuthorization() error = %v", err)
	}

	return &domain.Task{
			ID:           "task-1",
			Model:        "gemini-3-pro-image-preview",
			RequestPath:  "/v1beta/models/gemini-3-pro-image-preview:generateContent",
			RequestQuery: "output=url",
		}, &domain.TaskPayload{
			TaskID:             "task-1",
			RequestBodyJSON:    []byte(`{"contents":[{"parts":[{"text":"draw cat"}]}]}`),
			ForwardHeaders:     map[string]string{"Content-Type": "application/json", "Accept": "application/json"},
			AuthorizationCrypt: authCiphertext,
		}
}
