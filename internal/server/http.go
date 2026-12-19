package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const MCPPath = "/"

const LegacyMCPPath = "/mcp"

const HealthPath = "/health"

// SAFETY: bounds each request body so one client cannot exhaust server memory.
const MaxRequestBodyBytes = 64 << 10

type bearerKey struct{}

var ErrMissingBearer = errors.New("auth_error: Authorization: Bearer <chill.institute token> header is required")

func HTTPTokenSource(ctx context.Context, _ *mcp.CallToolRequest) (string, error) {
	token, _ := ctx.Value(bearerKey{}).(string)
	if token == "" {
		return "", ErrMissingBearer
	}
	return token, nil
}

func RequireBearer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		token, ok := bearerFromHeader(request.Header.Get("Authorization"))
		if !ok {
			writer.Header().Set("WWW-Authenticate", `Bearer realm="chill.institute", error="invalid_token"`)
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(writer).Encode(map[string]string{
				"error":   "unauthorized",
				"message": "send Authorization: Bearer <chill.institute token>",
			})
			return
		}
		next.ServeHTTP(writer, request.WithContext(context.WithValue(request.Context(), bearerKey{}, token)))
	})
}

func bearerFromHeader(value string) (string, bool) {
	scheme, token, found := strings.Cut(strings.TrimSpace(value), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	if token == "" || len(token) > 4096 {
		return "", false
	}
	for _, r := range token {
		if r <= ' ' || r > '~' {
			return "", false
		}
	}
	return token, true
}

// SAFETY: refuses JSON-RPC batches so one request cannot fan out into concurrent Engine calls.
func rejectBatches(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, MaxRequestBodyBytes))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(writer, fmt.Sprintf("request body exceeds %d bytes", tooLarge.Limit), http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(writer, "failed to read body", http.StatusBadRequest)
			return
		}
		if trimmed := bytes.TrimLeft(body, " \t\r\n"); len(trimmed) > 0 && trimmed[0] == '[' {
			http.Error(writer, "JSON-RPC batching is not supported", http.StatusBadRequest)
			return
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(writer, request)
	})
}

func (server *Server) Handler() http.Handler {
	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server.mcp }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
		MaxRequestBodyBytes:          MaxRequestBodyBytes,
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+HealthPath, func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Cache-Control", "no-store")
		_, _ = writer.Write([]byte(`{"status":"ok"}` + "\n"))
	})
	gated := RequireBearer(rejectBatches(streamable))
	mux.Handle("POST "+MCPPath+"{$}", gated)
	mux.Handle("POST "+LegacyMCPPath, gated)
	return mux
}
