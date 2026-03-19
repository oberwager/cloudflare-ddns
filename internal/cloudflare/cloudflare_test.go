package cloudflare

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/oberwager/cloudflare-ddns/internal/config"
	"github.com/oberwager/cloudflare-ddns/internal/retry"
)

type mockTransport struct {
	server *httptest.Server
}

func (m *mockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	serverURL, _ := url.Parse(m.server.URL)
	req.URL.Scheme = serverURL.Scheme
	req.URL.Host = serverURL.Host
	return m.server.Client().Transport.RoundTrip(req)
}

func withMockServer(t *testing.T, handler http.HandlerFunc, fn func()) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()

	orig := retry.HTTPClient
	retry.HTTPClient = &http.Client{
		Transport: &mockTransport{server: server},
		Timeout:   orig.Timeout,
	}
	defer func() { retry.HTTPClient = orig }()

	fn()
}

func TestCfAPI(t *testing.T) {
	tests := []struct {
		name        string
		method      string
		body        any
		response    string
		statusCode  int
		wantErr     bool
		errContains string
	}{
		{
			name:       "successful GET",
			method:     "GET",
			response:   `{"success": true}`,
			statusCode: http.StatusOK,
		},
		{
			name:       "successful POST with body",
			method:     "POST",
			body:       map[string]string{"test": "value"},
			response:   `{"success": true}`,
			statusCode: http.StatusOK,
		},
		{
			name:        "bad request error",
			method:      "GET",
			response:    `{"error": "bad request"}`,
			statusCode:  http.StatusBadRequest,
			wantErr:     true,
			errContains: "HTTP 400",
		},
		{
			name:        "server error",
			method:      "GET",
			response:    `{"error": "internal error"}`,
			statusCode:  http.StatusInternalServerError,
			wantErr:     true,
			errContains: "HTTP 500",
		},
		{
			name:        "forbidden",
			method:      "GET",
			response:    `{"error": "forbidden"}`,
			statusCode:  http.StatusForbidden,
			wantErr:     true,
			errContains: "HTTP 403",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tt.method {
					t.Errorf("method = %s, want %s", r.Method, tt.method)
				}
				if auth := r.Header.Get("Authorization"); auth != "Bearer test-token" {
					t.Errorf("Authorization = %q, want %q", auth, "Bearer test-token")
				}
				if ct := r.Header.Get("Content-Type"); ct != "application/json" {
					t.Errorf("Content-Type = %q, want %q", ct, "application/json")
				}
				w.WriteHeader(tt.statusCode)
				w.Write([]byte(tt.response))
			}))
			defer server.Close()

			_, err := cfAPI(context.Background(), tt.method, server.URL, "test-token", tt.body)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("error %q should contain %q", err.Error(), tt.errContains)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestCfAPIUnmarshalableBody(t *testing.T) {
	_, err := cfAPI(context.Background(), "POST", "http://localhost", "token", make(chan int))
	if err == nil || !strings.Contains(err.Error(), "marshal request body") {
		t.Errorf("expected marshal error, got %v", err)
	}
}

func TestCfAPICancelledContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := cfAPI(ctx, "GET", server.URL, "token", nil)
	if err == nil {
		t.Fatal("expected error for cancelled context")
	}
}

func TestUpsertRecord(t *testing.T) {
	tests := []struct {
		name        string
		handler     http.HandlerFunc
		proxied     bool
		wantErr     bool
		errContains string
	}{
		{
			name: "creates new record when none exists",
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET":
					json.NewEncoder(w).Encode(ListRecordsResponse{Success: true, Result: []Record{}})
				case r.Method == "POST":
					json.NewEncoder(w).Encode(map[string]bool{"success": true})
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			},
		},
		{
			name: "updates existing record with different IP",
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET":
					json.NewEncoder(w).Encode(ListRecordsResponse{
						Success: true,
						Result: []Record{{
							ID: "rec123", Type: "A", Name: "test.example.com",
							Content: "9.9.9.9", Proxied: true, TTL: 300,
						}},
					})
				case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/rec123"):
					json.NewEncoder(w).Encode(map[string]bool{"success": true})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
		},
		{
			name: "skips update when record unchanged",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					json.NewEncoder(w).Encode(ListRecordsResponse{
						Success: true,
						Result: []Record{{
							ID: "rec123", Type: "A", Name: "test.example.com",
							Content: "1.2.3.4", Proxied: false, TTL: 300,
						}},
					})
					return
				}
				t.Error("unexpected write request - record should be unchanged")
				w.WriteHeader(http.StatusBadRequest)
			},
		},
		{
			name: "skips update for proxied record with TTL=1",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					json.NewEncoder(w).Encode(ListRecordsResponse{
						Success: true,
						Result: []Record{{
							ID: "rec123", Type: "A", Name: "test.example.com",
							Content: "1.2.3.4", Proxied: true, TTL: 1,
						}},
					})
					return
				}
				t.Error("unexpected write request - proxied TTL=1 should match any TTL")
				w.WriteHeader(http.StatusBadRequest)
			},
			proxied: true,
		},
		{
			name: "updates first record when multiple exist",
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET":
					json.NewEncoder(w).Encode(ListRecordsResponse{
						Success: true,
						Result: []Record{
							{ID: "rec1", Content: "9.9.9.9", Proxied: false, TTL: 300},
							{ID: "rec2", Content: "8.8.8.8", Proxied: false, TTL: 300},
						},
					})
				case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/rec1"):
					json.NewEncoder(w).Encode(map[string]bool{"success": true})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
		},
		{
			name: "error listing records - HTTP failure",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"errors": ["forbidden"]}`))
			},
			wantErr:     true,
			errContains: "HTTP 403",
		},
		{
			name: "error listing records - invalid JSON",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`{invalid json`))
			},
			wantErr:     true,
			errContains: "unmarshal list response",
		},
		{
			name: "error listing records - API success false",
			handler: func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(ListRecordsResponse{
					Success: false,
					Errors:  []string{"rate limited"},
				})
			},
			wantErr:     true,
			errContains: "list API error",
		},
		{
			name: "error creating record",
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case "GET":
					json.NewEncoder(w).Encode(ListRecordsResponse{Success: true, Result: []Record{}})
				case "POST":
					w.WriteHeader(http.StatusBadRequest)
					w.Write([]byte(`{"errors": ["invalid record"]}`))
				}
			},
			wantErr:     true,
			errContains: "create record",
		},
		{
			name: "error updating record",
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case "GET":
					json.NewEncoder(w).Encode(ListRecordsResponse{
						Success: true,
						Result:  []Record{{ID: "rec1", Content: "9.9.9.9"}},
					})
				case "PUT":
					w.WriteHeader(http.StatusInternalServerError)
					w.Write([]byte(`{"errors": ["internal error"]}`))
				}
			},
			wantErr:     true,
			errContains: "update record",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withMockServer(t, tt.handler, func() {
				err := upsertRecord(context.Background(), "token", "zone123", "test.example.com", "A", "1.2.3.4", tt.proxied, 300)

				if tt.wantErr {
					if err == nil {
						t.Fatal("expected error, got nil")
					}
					if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
						t.Errorf("error %q should contain %q", err.Error(), tt.errContains)
					}
				} else if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
		})
	}
}

func TestProcessZone(t *testing.T) {
	tests := []struct {
		name        string
		handler     http.HandlerFunc
		zone        config.Zone
		ipv4        string
		ipv6        string
		wantErr     bool
		errContains string
	}{
		{
			name: "success with multiple subdomains",
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/zones/zone123") && r.Method == "GET":
					json.NewEncoder(w).Encode(ZoneResponse{
						Success: true,
						Result: struct {
							Name string `json:"name"`
						}{Name: "example.com"},
					})
				case strings.Contains(r.URL.Path, "/dns_records") && r.Method == "GET":
					json.NewEncoder(w).Encode(ListRecordsResponse{Success: true, Result: []Record{}})
				case strings.Contains(r.URL.Path, "/dns_records") && r.Method == "POST":
					json.NewEncoder(w).Encode(map[string]bool{"success": true})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
			zone: config.Zone{
				ZoneID: "zone123",
				Subdomains: []config.Subdomain{
					{Name: "www", Proxied: true},
					{Name: "api", Proxied: false},
				},
			},
			ipv4: "1.2.3.4",
		},
		{
			name: "success with IPv6",
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/zones/zone123") && r.Method == "GET":
					json.NewEncoder(w).Encode(ZoneResponse{
						Success: true,
						Result: struct {
							Name string `json:"name"`
						}{Name: "example.com"},
					})
				case strings.Contains(r.URL.Path, "/dns_records") && r.Method == "GET":
					json.NewEncoder(w).Encode(ListRecordsResponse{Success: true, Result: []Record{}})
				case strings.Contains(r.URL.Path, "/dns_records") && r.Method == "POST":
					json.NewEncoder(w).Encode(map[string]bool{"success": true})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
			zone: config.Zone{
				ZoneID:     "zone123",
				Subdomains: []config.Subdomain{{Name: "www", Proxied: true}},
			},
			ipv4: "1.2.3.4",
			ipv6: "2001:db8::1",
		},
		{
			name: "success with root domain (@)",
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/zones/zone123") && r.Method == "GET":
					json.NewEncoder(w).Encode(ZoneResponse{
						Success: true,
						Result: struct {
							Name string `json:"name"`
						}{Name: "example.com"},
					})
				case strings.Contains(r.URL.Path, "/dns_records") && r.Method == "GET":
					json.NewEncoder(w).Encode(ListRecordsResponse{Success: true, Result: []Record{}})
				case strings.Contains(r.URL.Path, "/dns_records") && r.Method == "POST":
					json.NewEncoder(w).Encode(map[string]bool{"success": true})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
			zone: config.Zone{
				ZoneID:     "zone123",
				Subdomains: []config.Subdomain{{Name: "@", Proxied: false}},
			},
			ipv4: "1.2.3.4",
		},
		{
			name: "success with zone-level TTL override",
			handler: func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/zones/zone123") && r.Method == "GET":
					json.NewEncoder(w).Encode(ZoneResponse{
						Success: true,
						Result: struct {
							Name string `json:"name"`
						}{Name: "example.com"},
					})
				case strings.Contains(r.URL.Path, "/dns_records") && r.Method == "GET":
					json.NewEncoder(w).Encode(ListRecordsResponse{Success: true, Result: []Record{}})
				case strings.Contains(r.URL.Path, "/dns_records") && r.Method == "POST":
					json.NewEncoder(w).Encode(map[string]bool{"success": true})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			},
			zone: config.Zone{
				ZoneID:     "zone123",
				TTL:        600,
				Subdomains: []config.Subdomain{{Name: "www", Proxied: false}},
			},
			ipv4: "1.2.3.4",
		},
		{
			name: "error fetching zone - HTTP failure",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte(`{"errors": ["internal error"]}`))
			},
			zone:        config.Zone{ZoneID: "zone123"},
			ipv4:        "1.2.3.4",
			wantErr:     true,
			errContains: "HTTP 500",
		},
		{
			name: "error fetching zone - invalid JSON",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`{not valid json`))
			},
			zone:        config.Zone{ZoneID: "zone123"},
			ipv4:        "1.2.3.4",
			wantErr:     true,
			errContains: "unmarshal zone response",
		},
		{
			name: "error fetching zone - API success false",
			handler: func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(ZoneResponse{
					Success: false,
					Errors:  []string{"invalid zone"},
				})
			},
			zone:        config.Zone{ZoneID: "zone123"},
			ipv4:        "1.2.3.4",
			wantErr:     true,
			errContains: "zone API error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withMockServer(t, tt.handler, func() {
				err := ProcessZone(context.Background(), "token", tt.zone, tt.ipv4, tt.ipv6, 300, 10)

				if tt.wantErr {
					if err == nil {
						t.Fatal("expected error, got nil")
					}
					if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
						t.Errorf("error %q should contain %q", err.Error(), tt.errContains)
					}
				} else if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
		})
	}
}

func TestProcessZoneSubdomainErrors(t *testing.T) {
	// ProcessZone logs subdomain errors but doesn't return them,
	// so we verify it completes without returning an error even when subdomains fail
	// FIXME: we should ideally verify that the errors are actually logged, or return an error instead
	handler := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/zones/zone123") && r.Method == "GET":
			json.NewEncoder(w).Encode(ZoneResponse{
				Success: true,
				Result: struct {
					Name string "json:\"name\""
				}{Name: "example.com"},
			})
		case strings.Contains(r.URL.Path, "/dns_records") && r.Method == "GET":
			// Fail all record listings to trigger subdomain errors
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"errors": ["forbidden"]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}

	withMockServer(t, handler, func() {
		zone := config.Zone{
			ZoneID: "zone123",
			Subdomains: []config.Subdomain{
				{Name: "www", Proxied: true},
				{Name: "api", Proxied: false},
			},
		}

		// Should complete without error even though subdomain updates fail
		err := ProcessZone(context.Background(), "token", zone, "1.2.3.4", "2001:db8::1", 300, 10)
		if err != nil {
			t.Fatalf("ProcessZone should not return subdomain errors, got: %v", err)
		}
	})
}

func TestProcessZoneConcurrency(t *testing.T) {
	var requestCount int
	handler := func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		switch {
		case strings.HasSuffix(r.URL.Path, "/zones/zone123") && r.Method == "GET":
			json.NewEncoder(w).Encode(ZoneResponse{
				Success: true,
				Result: struct {
					Name string "json:\"name\""
				}{Name: "example.com"},
			})
		case strings.Contains(r.URL.Path, "/dns_records") && r.Method == "GET":
			json.NewEncoder(w).Encode(ListRecordsResponse{Success: true, Result: []Record{}})
		case strings.Contains(r.URL.Path, "/dns_records") && r.Method == "POST":
			json.NewEncoder(w).Encode(map[string]bool{"success": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}

	withMockServer(t, handler, func() {
		zone := config.Zone{
			ZoneID: "zone123",
			Subdomains: []config.Subdomain{
				{Name: "a"}, {Name: "b"}, {Name: "c"},
				{Name: "d"}, {Name: "e"},
			},
		}

		err := ProcessZone(context.Background(), "token", zone, "1.2.3.4", "", 300, 2)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// 1 zone fetch + 5 subdomains * (1 list + 1 create) = 11 requests
		expectedMin := 11
		if requestCount < expectedMin {
			t.Errorf("expected at least %d requests, got %d", expectedMin, requestCount)
		}
	})
}
