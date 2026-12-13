package main

import (
	"bytes"
	"context"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chill-institute/chill-cli/v2/pkg/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRunUsageAndVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage") {
		t.Fatalf("run(nil) = %d, stderr %q", code, stderr.String())
	}
	stderr.Reset()
	if code := run([]string{"bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("run(bogus) = %d", code)
	}
	if code := run([]string{"version"}, &stdout, &stderr); code != 0 || !strings.HasPrefix(stdout.String(), "chill-mcp dev") {
		t.Fatalf("run(version) = %d, stdout %q", code, stdout.String())
	}
}

func TestStdioHelpWritesToStderr(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"stdio", "--help"}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "-profile") || stdout.Len() != 0 {
		t.Fatalf("run(stdio --help) = %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
}

func TestStdioRequiresToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"api_base_url":"https://api.example.test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"stdio", "--config", path}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "chilly auth login") {
		t.Fatalf("run(stdio) = %d, stderr %q", code, stderr.String())
	}
}

func TestHTTPServesHealthAndStops(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	_ = listener.Close()
	t.Setenv(envListenHost, "127.0.0.1")
	t.Setenv(envListenPort, port)
	t.Setenv(envAPIBaseURL, "http://127.0.0.1:9")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runHTTP(ctx, slog.New(slog.DiscardHandler)) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := runHealth(context.Background()); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("health never became ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// net/http's Shutdown waits up to 5s for a pooled connection that never sent a
	// request; the default client can leave one behind right after a health check.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	response, err := client.Post("http://127.0.0.1:"+port+"/mcp", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status without bearer = %d", response.StatusCode)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runHTTP() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
	}
	if err := runHealth(context.Background()); err == nil {
		t.Fatal("health still succeeds after shutdown")
	}
}

func TestStdioProcess(t *testing.T) {
	args := flag.Args()
	if len(args) == 0 || args[0] != "stdio" {
		return
	}
	os.Exit(run(args, os.Stdout, os.Stderr))
}

func stdioCommand(t *testing.T, hosts string, args ...string) *exec.Cmd {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	store, err := config.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(config.Config{APIBaseURL: hosts, AuthToken: "test-token"}); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := []string{"-test.run=^TestStdioProcess$", "--", "stdio", "--config", path}
	return exec.CommandContext(t.Context(), executable, append(argv, args...)...)
}

func TestStdioRejectsInvalidEndpoints(t *testing.T) {
	for _, cmd := range []*exec.Cmd{
		stdioCommand(t, "http://example.org"),
		stdioCommand(t, "http://127.0.0.1:9,https://example.org/path"),
		stdioCommand(t, "https://example.org", "--api-url", "https://example.org,"),
	} {
		output, err := cmd.CombinedOutput()
		if err == nil || !bytes.Contains(output, []byte("api-base-url")) || bytes.Contains(output, []byte("serving chill.institute")) {
			t.Errorf("startup err=%v output=%s", err, output)
		}
	}
}

func TestStdioEndpointPolicy(t *testing.T) {
	for _, status := range []int{503, 307, 308} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var primaryCalls, secondaryCalls atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				primaryCalls.Add(1)
				if r.URL.Path == "/repeat" {
					t.Error("write replayed")
					return
				}
				if status != 503 {
					w.Header().Set("Location", "/repeat")
				}
				w.WriteHeader(status)
			}))
			defer primary.Close()
			secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				secondaryCalls.Add(1)
				if !strings.HasSuffix(r.URL.Path, "/Search") || r.Header.Get("Authorization") != "Bearer test-token" {
					t.Error("unexpected fallback request")
				}
				_, _ = w.Write([]byte(`{"query":"dune","results":[]}`))
			}))
			defer secondary.Close()
			hosts := primary.URL
			if status == 503 {
				hosts += "," + secondary.URL
			}
			cmd := stdioCommand(t, hosts)
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = session.Close() }()
			wantPrimary, wantSecondary := int32(1), int32(0)
			prefix := "write_redirect:"
			if status == 503 {
				result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "search_releases", Arguments: map[string]any{"query": "dune"}})
				if err != nil || result.IsError {
					t.Errorf("search result=%v err=%v", result, err)
				}
				wantPrimary, wantSecondary = 2, 1
				prefix = "api_error:"
			}
			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "add_transfer", Arguments: map[string]any{"url": "https://example.org/release"}})
			if err != nil || !result.IsError || !strings.HasPrefix(result.Content[0].(*mcp.TextContent).Text, prefix) {
				t.Errorf("transfer result=%v err=%v", result, err)
			}
			if primaryCalls.Load() != wantPrimary || secondaryCalls.Load() != wantSecondary {
				t.Errorf("requests: primary=%d secondary=%d", primaryCalls.Load(), secondaryCalls.Load())
			}
		})
	}
}
