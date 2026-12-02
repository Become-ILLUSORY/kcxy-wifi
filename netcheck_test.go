package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIsCleanCaptiveProbe(t *testing.T) {
	cases := []struct {
		name     string
		code     int
		location string
		want     bool
	}{
		{"204 无重定向", http.StatusNoContent, "", true},
		{"200 HTML 劫持页", http.StatusOK, "", false},
		{"204 但带重定向", http.StatusNoContent, "http://10.147.103.3/eportal/", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.location != "" {
					w.Header().Set("Location", tc.location)
				}
				w.WriteHeader(tc.code)
			}))
			defer srv.Close()

			if got := isCleanCaptiveProbe(srv.Client(), srv.URL); got != tc.want {
				t.Fatalf("isCleanCaptiveProbe = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsCleanTestPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("<html>normal page</html>"))
		case "/portal":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("<html>wlanuserip=1.2.3.4 eportal</html>"))
		case "/redirect":
			http.Redirect(w, r, "/portal", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cases := map[string]bool{
		"/ok":       true,
		"/portal":   false,
		"/redirect": false,
	}
	for path, want := range cases {
		if got := isCleanTestPage(srv.Client(), srv.URL+path, ""); got != want {
			t.Errorf("isCleanTestPage(%s) = %v, want %v", path, got, want)
		}
	}
}
