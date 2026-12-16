package utils

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// resetConfigSource restores the default config source after a test.
func resetConfigSource(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if err := SetConfigSource("", ""); err != nil {
			t.Fatalf("reset config source: %v", err)
		}
	})
}

func TestParseGitHubRepository(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
		wantErr  bool
	}{
		{"empty is default", "", defaultConfigRepository, false},
		{"owner/repo", "diadata-org/decentral-feeder", "diadata-org/decentral-feeder", false},
		{"github.com prefix", "github.com/diadata-org/decentral-feeder", "diadata-org/decentral-feeder", false},
		{"https URL", "https://github.com/diadata-org/decentral-feeder", "diadata-org/decentral-feeder", false},
		{"URL with .git and slash", "https://github.com/diadata-org/decentral-feeder.git/", "diadata-org/decentral-feeder", false},
		{"whitespace", "  diadata-org/decentral-feeder  ", "diadata-org/decentral-feeder", false},
		{"missing repo", "diadata-org", "", true},
		{"too many segments", "diadata-org/decentral-feeder/config", "", true},
		{"other host", "https://gitlab.com/diadata-org/decentral-feeder", "", true},
		{"invalid characters", "diadata-org/decentral feeder", "", true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseGitHubRepository(tc.input)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.expected {
				t.Errorf("got %q, want %q", got, tc.expected)
			}
		})
	}
}

func TestParseConfigBaseDir(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
		wantErr  bool
	}{
		{"empty is default", "", "config", false},
		{"base directory", "config", "config", false},
		{"nested base directory", "/configs/prod/", "configs/prod", false},
		{"backslashes", `configs\prod`, "configs/prod", false},
		{"config directory", "config/exchangePairs", "config", false},
		{"config file", "config/pools/UniswapV3.json", "config", false},
		{"config file, upper-case extension", "config/pools/UniswapV3.JSON", "config", false},
		{"feeds file", "config/feeds/feeds.json", "config", false},
		{"repository root", "/", ".", false},
		{"config directory at root", "exchangePairs", ".", false},
		{"cleaned", "config/./sub/../exchangePairs", "config", false},
		{"file outside config directory", "config/markets.json", "", true},
		{"escapes repository", "../config", "", true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseConfigBaseDir(tc.input)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.expected {
				t.Errorf("got %q, want %q", got, tc.expected)
			}
		})
	}
}

func TestConfigSource(t *testing.T) {
	resetConfigSource(t)
	if err := SetConfigSource("github.com/acme/feeder-configs", "deploy/config/exchangePairs/Binance.json"); err != nil {
		t.Fatal(err)
	}

	testCases := []struct {
		directory string
		wantRepo  string
		wantPath  string
	}{
		{"exchangePairs", "acme/feeder-configs", "deploy/config/exchangePairs/Binance.json"},
		{"pools", "acme/feeder-configs", "deploy/config/pools/Binance.json"},
		{"symbolIdentification", "acme/feeder-configs", "deploy/config/symbolIdentification/Binance.json"},
		// Feeds are read from the same source.
		{"feeds", "acme/feeder-configs", "deploy/config/feeds/Binance.json"},
	}
	for _, tc := range testCases {
		t.Run(tc.directory, func(t *testing.T) {
			repo, baseDir := configSource()
			if repo != tc.wantRepo {
				t.Errorf("repository = %q, want %q", repo, tc.wantRepo)
			}
			if got := resolveConfigFilePath(baseDir, tc.directory, "Binance"); got != tc.wantPath {
				t.Errorf("path = %q, want %q", got, tc.wantPath)
			}
		})
	}
}

func TestSetConfigSourceKeepsSourceOnError(t *testing.T) {
	resetConfigSource(t)
	if err := SetConfigSource("acme/feeder-configs", "deploy"); err != nil {
		t.Fatal(err)
	}
	if err := SetConfigSource("not-a-repository", "config"); err == nil {
		t.Fatal("expected error for invalid repository")
	}
	if err := SetConfigSource("acme/other", "config/markets.json"); err == nil {
		t.Fatal("expected error for file outside a config directory")
	}
	repo, baseDir := configSource()
	if repo != "acme/feeder-configs" || baseDir != "deploy" {
		t.Errorf("source = %q, %q; want the previous acme/feeder-configs, deploy", repo, baseDir)
	}
}

// githubTestServer serves the contents API for a single file. Requests are recorded.
type githubTestServer struct {
	*httptest.Server
	requests  []*http.Request
	responses []func(w http.ResponseWriter)
}

func newGitHubTestServer(t *testing.T, responses ...func(w http.ResponseWriter)) *githubTestServer {
	t.Helper()
	s := &githubTestServer{responses: responses}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests = append(s.requests, r)
		i := len(s.requests) - 1
		if i >= len(s.responses) {
			i = len(s.responses) - 1
		}
		s.responses[i](w)
	}))
	t.Cleanup(s.Close)

	oldURL, oldSleep := githubAPIBaseURL, sleep
	githubAPIBaseURL = s.URL
	t.Cleanup(func() { githubAPIBaseURL, sleep = oldURL, oldSleep })
	return s
}

func contentResponse(content string, remaining int) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
		_ = json.NewEncoder(w).Encode(GitHubContent{
			Content:  base64.StdEncoding.EncodeToString([]byte(content)),
			Encoding: "base64",
		})
	}
}

func rateLimitedResponse(w http.ResponseWriter) {
	w.Header().Set("X-RateLimit-Remaining", "0")
	w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Unix()+60, 10))
	w.WriteHeader(http.StatusForbidden)
}

func TestReadFromRemote(t *testing.T) {
	resetConfigSource(t)
	if err := SetConfigSource("acme/feeder-configs", "deploy config"); err != nil {
		t.Fatal(err)
	}

	t.Run("success with escaped path and ref", func(t *testing.T) {
		srv := newGitHubTestServer(t, contentResponse(`{"ok":true}`, 42))
		var slept []time.Duration
		sleep = func(d time.Duration) { slept = append(slept, d) }

		data, err := readFromRemote("pools", "Crypto.com", "feature/x")
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != `{"ok":true}` {
			t.Errorf("data = %s", data)
		}
		r := srv.requests[0]
		if got, want := r.URL.EscapedPath(), "/repos/acme/feeder-configs/contents/deploy%20config/pools/Crypto.com.json"; got != want {
			t.Errorf("path = %s, want %s", got, want)
		}
		if got := r.URL.Query().Get("ref"); got != "feature/x" {
			t.Errorf("ref = %q, want feature/x", got)
		}
		if len(slept) != 1 {
			t.Errorf("slept %v, want only the throttling pause", slept)
		}
	})

	t.Run("last request of the limit is still used", func(t *testing.T) {
		srv := newGitHubTestServer(t, contentResponse(`{}`, 0))
		var slept []time.Duration
		sleep = func(d time.Duration) { slept = append(slept, d) }

		if _, err := readFromRemote("pools", "Binance", ""); err != nil {
			t.Fatal(err)
		}
		if len(srv.requests) != 1 || len(slept) != 1 {
			t.Errorf("requests = %d, sleeps = %v; want 1 request and no rate limit wait", len(srv.requests), slept)
		}
	})

	t.Run("missing rate limit header does not wait", func(t *testing.T) {
		srv := newGitHubTestServer(t, func(w http.ResponseWriter) {
			_ = json.NewEncoder(w).Encode(GitHubContent{Content: base64.StdEncoding.EncodeToString([]byte("{}")), Encoding: "base64"})
		})
		var slept []time.Duration
		sleep = func(d time.Duration) { slept = append(slept, d) }

		if _, err := readFromRemote("pools", "Binance", ""); err != nil {
			t.Fatal(err)
		}
		if len(srv.requests) != 1 || len(slept) != 1 {
			t.Errorf("requests = %d, sleeps = %v; want 1 request and no rate limit wait", len(srv.requests), slept)
		}
	})

	t.Run("rate limited request waits and retries", func(t *testing.T) {
		srv := newGitHubTestServer(t, rateLimitedResponse, contentResponse(`{"retried":true}`, 4999))
		var slept []time.Duration
		sleep = func(d time.Duration) { slept = append(slept, d) }

		data, err := readFromRemote("pools", "Binance", "")
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != `{"retried":true}` || len(srv.requests) != 2 {
			t.Errorf("data = %s after %d requests, want retried content after 2", data, len(srv.requests))
		}
		if len(slept) != 2 || slept[1] < 60*time.Second || slept[1] > 91*time.Second {
			t.Errorf("sleeps = %v, want throttling pause and ~90s rate limit wait", slept)
		}
	})

	t.Run("not found", func(t *testing.T) {
		newGitHubTestServer(t, func(w http.ResponseWriter) {
			w.Header().Set("X-RateLimit-Remaining", "10")
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		})
		sleep = func(time.Duration) {}

		_, err := readFromRemote("pools", "Unknown", "")
		if err == nil || !strings.Contains(err.Error(), "404") {
			t.Errorf("err = %v, want 404 error", err)
		}
	})

	t.Run("file too large for inline content", func(t *testing.T) {
		newGitHubTestServer(t, func(w http.ResponseWriter) {
			_ = json.NewEncoder(w).Encode(GitHubContent{Content: "", Encoding: "none"})
		})
		sleep = func(time.Duration) {}

		if _, err := readFromRemote("pools", "Binance", ""); err == nil {
			t.Error("expected error for encoding none")
		}
	})
}

func TestGetConfig(t *testing.T) {
	resetConfigSource(t)

	serverError := func(w http.ResponseWriter) { http.Error(w, "unavailable", http.StatusBadGateway) }
	notFound := func(w http.ResponseWriter) { http.Error(w, "Not Found", http.StatusNotFound) }

	testCases := []struct {
		name         string
		responses    []func(w http.ResponseWriter)
		wantData     string
		wantErr      bool
		wantRequests int
	}{
		{"success", []func(http.ResponseWriter){contentResponse(`{"a":1}`, 10)}, `{"a":1}`, false, 1},
		{"transient error is retried", []func(http.ResponseWriter){serverError, contentResponse(`{"a":2}`, 10)}, `{"a":2}`, false, 2},
		{"transient errors exhaust attempts", []func(http.ResponseWriter){serverError}, "", true, remoteConfigAttempts},
		// No retry and, deliberately, no local fallback.
		{"not found fails at once", []func(http.ResponseWriter){notFound}, "", true, 1},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGitHubTestServer(t, tc.responses...)
			sleep = func(time.Duration) {}

			data, err := GetConfig("pools", "Binance", "")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if string(data) != tc.wantData {
				t.Errorf("data = %q, want %q", data, tc.wantData)
			}
			if len(srv.requests) != tc.wantRequests {
				t.Errorf("requests = %d, want %d", len(srv.requests), tc.wantRequests)
			}
		})
	}
}
