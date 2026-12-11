package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const kimiDeclaration = `{"type":"function","function":{"name":"web_search","description":"Official search","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}}`

func TestKimiFormulaTools(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		wantError  bool
	}{
		{"valid", `{"tools":[` + kimiDeclaration + `]}`, 200, false},
		{"missing", `{}`, 200, true},
		{"duplicate", `{"tools":[` + kimiDeclaration + `,` + kimiDeclaration + `]}`, 200, true},
		{"wrong name", strings.Replace(`{"tools":[`+kimiDeclaration+`]}`, "web_search", "fetch", 1), 200, true},
		{"builtin", `{"tools":[{"type":"builtin_function","function":{"name":"$web_search"}}]}`, 200, true},
		{"unknown field", `{"tools":[{"type":"function","function":{"name":"web_search","strict":true,"parameters":{"type":"object"}}}]}`, 200, true},
		{"invalid schema", `{"tools":[{"type":"function","function":{"name":"web_search","parameters":null}}]}`, 200, true},
		{"malformed", `{`, 200, true},
		{"oversized", strings.Repeat(" ", kimiFormulaMaxBytes+1), 200, true},
		{"auth", `{"error":"secret-value"}`, 401, true},
		{"rate limited", `{}`, 429, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "GET" || r.URL.Path != "/custom"+kimiFormulaPath+"/tools" || r.Header.Get("Authorization") != "Bearer secret-value" {
					t.Error("incorrect Formula request")
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			m := CreateModel("moonshotai", "kimi-k3.1-pro", Options{APIKey: "secret-value", BaseURL: srv.URL + "/custom/", HTTPClient: srv.Client()})
			formula, err := KimiFormulaForModel(m)
			if err != nil {
				t.Fatal(err)
			}
			tools, err := formula.Tools(t.Context())
			if (err != nil) != tc.wantError || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if err != nil && strings.Contains(err.Error(), "secret-value") {
				t.Fatal("credential in error")
			}
			if !tc.wantError {
				got := tools["web_search"]
				if got.IsProviderTool() || got.Description != "Official search" || !json.Valid(got.InputSchema) {
					t.Fatalf("incorrect function: %+v", got)
				}
			}
		})
	}
}

func TestKimiFormulaExecute(t *testing.T) {
	const arguments = "{ \"query\" : \"official Go release\" }"
	const encrypted = "----MOONSHOT ENCRYPTED BEGIN----\nopaque+/=\n----MOONSHOT ENCRYPTED END----\n"
	for _, tc := range []struct {
		name, response, want string
		wantError            bool
	}{
		{"encrypted", mustKimiJSON(map[string]any{"status": "succeeded", "context": map[string]any{"encrypted_output": encrypted}}), encrypted, false},
		{"plain priority", `{"status":"succeeded","context":{"output":"plain","encrypted_output":"opaque"}}`, "plain", false},
		{"empty plain", `{"status":"succeeded","context":{"output":"","encrypted_output":"opaque"}}`, "opaque", false},
		{"failed", `{"status":"failed","context":{"output":"ignored"}}`, "", true},
		{"pending", `{"status":"running","context":{"output":"ignored"}}`, "", true},
		{"missing status", `{"context":{"output":"ignored"}}`, "", true},
		{"empty", `{"status":"succeeded","context":{}}`, "", true},
		{"wrong output type", `{"status":"succeeded","context":{"output":{"search_results":[]}}}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "POST" || r.URL.Path != kimiFormulaPath+"/fibers" || r.Header.Get("Authorization") != "Bearer key" {
					t.Error("incorrect fiber request")
				}
				var body struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}
				if json.NewDecoder(r.Body).Decode(&body) != nil || body.Name != "web_search" || body.Arguments != arguments {
					t.Errorf("function arguments not preserved: %+v", body)
				}
				fmt.Fprint(w, tc.response)
			}))
			defer srv.Close()
			c := &KimiFormula{base: srv.URL, key: "key", http: srv.Client()}
			got, err := c.Execute(t.Context(), "web_search", arguments)
			if (err != nil) != tc.wantError || got != tc.want || calls != 1 {
				t.Fatalf("calls=%d output=%q err=%v", calls, got, err)
			}
		})
	}
}

func mustKimiJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestKimiFormulaRejectsInvalidCall(t *testing.T) {
	c := &KimiFormula{}
	for _, tc := range []struct{ name, args string }{{"fetch", `{}`}, {"web_search", `null`}, {"web_search", `[]`}, {"web_search", `bad`}, {"web_search", strings.Repeat(" ", 16<<10+1)}} {
		t.Run(tc.name+tc.args[:min(len(tc.args), 8)], func(t *testing.T) {
			if _, err := c.Execute(t.Context(), tc.name, tc.args); err == nil {
				t.Fatal("accepted invalid call")
			}
		})
	}
	if _, err := KimiFormulaForModel(nil); err == nil {
		t.Fatal("accepted missing model")
	}
}

func TestKimiFormulaRedirectAndCancellation(t *testing.T) {
	t.Run("redirect", func(t *testing.T) {
		var downstream int
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { downstream++; t.Error("credentialed redirect followed") }))
		defer target.Close()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		}))
		defer srv.Close()
		client := srv.Client()
		m := CreateModel("moonshotai", "kimi-k3.1-pro", Options{APIKey: "key", BaseURL: srv.URL, HTTPClient: client})
		c, err := KimiFormulaForModel(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.Tools(t.Context()); err == nil || downstream != 0 {
			t.Fatalf("downstream=%d err=%v", downstream, err)
		}
		if client.CheckRedirect != nil {
			t.Fatal("caller client mutated")
		}
	})
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		c := &KimiFormula{base: "https://api.moonshot.ai/v1", key: "key", http: http.DefaultClient}
		if _, err := c.Tools(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := &KimiFormula{base: "https://api.moonshot.ai/v1", key: "key", http: &http.Client{Transport: kimiRoundTrip(func(r *http.Request) (*http.Response, error) { <-r.Context().Done(); return nil, r.Context().Err() })}}
			start := time.Now()
			_, err := c.Tools(t.Context())
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != kimiFormulaTimeout {
				t.Fatalf("elapsed=%s err=%v", time.Since(start), err)
			}
		})
	})
	t.Run("default origin", func(t *testing.T) {
		p := newKimiProvider(Options{APIKey: "key", HTTPClient: &http.Client{Transport: kimiRoundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://api.moonshot.ai/v1"+kimiFormulaPath+"/tools" {
				t.Error("wrong default origin")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"tools":[` + kimiDeclaration + `]}`)), Header: make(http.Header)}, nil
		})}})
		if _, err := p.search.Tools(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

type kimiRoundTrip func(*http.Request) (*http.Response, error)

func (f kimiRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
