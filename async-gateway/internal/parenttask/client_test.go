package parenttask

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"banana-async-gateway/internal/config"
)

func TestControlResponseLimitsAndDiagnostics(t *testing.T) {
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	const success = `{"success":true,"data":{"kind":"ordinary"}}`
	const denied = `{"code":"grant_denied"}`
	padded := func(body string, size int) string { return body + strings.Repeat(" ", size-len(body)) }
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
		detail string
	}{
		{"ordinary", 200, padded(success, 4096), nil, ""},
		{"denied", 403, padded(denied, 4096), ErrDenied, ""},
		{"expired", 403, `{"code":"managed_key_expired"}`, ErrKeyExpired, ""},
		{"oversized success", 200, padded(success, 4097), ErrUnavailable, "reason=body_too_large"},
		{"oversized denial", 403, padded(denied, 4097), ErrUnavailable, "reason=body_too_large"},
		{"rate limited", 429, "private-response", ErrUnavailable, "status=429"},
		{"missing route", 404, "private-response", ErrUnavailable, "status=404"},
		{"invalid json", 200, "private-response", ErrUnavailable, "reason=invalid_json"},
		{"unknown denial", 403, `{"code":"private-response"}`, ErrUnavailable, "reason=unknown_denial"},
		{"invalid identity", 200, `{"success":true,"data":{"kind":"private-response"}}`, ErrUnavailable, "reason=invalid_identity"},
		{"timeout", 0, "", ErrUnavailable, "reason=timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer api.Close()
			c := New(config.Config{ManagedTasksEnabled: true, NewAPIBaseURL: api.URL, NewAPITaskSecret: strings.Repeat("secret", 6), OwnerHashSecret: "test"})
			ctx := context.Background()
			if tc.status == 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Time{})
				defer cancel()
			}
			logs.Reset()
			_, err := c.Authorize(ctx, "Bearer private-key")
			if !errors.Is(err, tc.want) {
				t.Fatalf("Authorize() error = %v, want %v", err, tc.want)
			}
			entry := logs.String()
			if tc.detail == "" {
				if entry != "" {
					t.Fatalf("unexpected failure log: %s", entry)
				}
				return
			}
			for _, want := range []string{"action=resolve", "stage=", tc.detail} {
				if !strings.Contains(entry, want) {
					t.Errorf("missing %q in %q", want, entry)
				}
			}
			for _, private := range []string{"private-key", "private-response", c.secret, api.URL} {
				if strings.Contains(entry, private) {
					t.Error("control log contains sensitive data")
				}
			}
		})
	}
}

func TestAcceptLogsUnconfirmedStatusWithoutResponseContent(t *testing.T) {
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var op operation
		if err := json.NewDecoder(r.Body).Decode(&op); err != nil {
			t.Error(err)
			return
		}
		if op.Action == "accept" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		io.WriteString(w, `{"success":true,"data":{"kind":"managed","token_id":42,"version":1,"state":"private-state"}}`)
	}))
	defer api.Close()
	c := New(config.Config{ManagedTasksEnabled: true, NewAPIBaseURL: api.URL, NewAPITaskSecret: strings.Repeat("x", 32)})
	if err := c.Accept(context.Background(), "img_test"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Accept() error = %v, want unavailable", err)
	}
	entry := logs.String()
	if !strings.Contains(entry, "action=accept") || !strings.Contains(entry, "action=status") ||
		!strings.Contains(entry, "reason=unexpected_state") || strings.Contains(entry, "private-state") {
		t.Fatalf("unexpected control diagnostics: %s", entry)
	}
}
