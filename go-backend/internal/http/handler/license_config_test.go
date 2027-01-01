package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequestActivationLicenseReturnsServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/activate" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"激活码已使用"}`))
	}))
	defer srv.Close()

	_, err := requestActivationLicense(srv.URL, "used-code", "kk.example.com")
	if err == nil || err.Error() != "激活码已使用" {
		t.Fatalf("requestActivationLicense error = %v, want 激活码已使用", err)
	}
}

func TestRequestActivationLicenseSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"license_key":"73bf3551-0000-0000-0000-000000000001","expire_time":1799999999000,"domain":"kk.example.com"}`))
	}))
	defer srv.Close()

	key, err := requestActivationLicense(srv.URL, "fresh-code", "kk.example.com")
	if err != nil {
		t.Fatalf("requestActivationLicense error = %v", err)
	}
	if key != "73bf3551-0000-0000-0000-000000000001" {
		t.Fatalf("requestActivationLicense key = %q", key)
	}
}

func TestCheckLicenseKey(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		body       string
		wantExists bool
		wantReason string
		wantErr    bool
	}{
		{
			name:       "valid license",
			statusCode: http.StatusOK,
			body:       `{"valid":true}`,
			wantExists: true,
		},
		{
			name:       "not a license key",
			statusCode: http.StatusOK,
			body:       `{"valid":false,"reason":"授权码不存在"}`,
			wantExists: false,
			wantReason: "授权码不存在",
		},
		{
			name:       "expired license still exists",
			statusCode: http.StatusOK,
			body:       `{"valid":false,"reason":"授权已过期"}`,
			wantExists: true,
			wantReason: "授权已过期",
		},
		{
			name:       "server error",
			statusCode: http.StatusInternalServerError,
			body:       `{"error":"boom"}`,
			wantErr:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/verify" {
					t.Fatalf("unexpected path %s", r.URL.Path)
				}
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			exists, reason, err := checkLicenseKey(srv.URL, "input-key", "kk.example.com")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("checkLicenseKey error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("checkLicenseKey error = %v", err)
			}
			if exists != tc.wantExists || reason != tc.wantReason {
				t.Fatalf("checkLicenseKey = (%v, %q), want (%v, %q)", exists, reason, tc.wantExists, tc.wantReason)
			}
		})
	}
}
