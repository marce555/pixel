package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestBuildStandaloneMuxServesDJRoutes(t *testing.T) {
	origWD, _ := os.Getwd()
	root := filepath.Clean(filepath.Join("..", ".."))
	if err := os.Chdir(root); err != nil {
		t.Fatalf("chdir root failed: %v", err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	musicDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(musicDir, "discoteque-80s"), 0755)
	mux := buildStandaloneMux(musicDir)

	reqDJ := httptest.NewRequest(http.MethodGet, "/dj", nil)
	recDJ := httptest.NewRecorder()
	mux.ServeHTTP(recDJ, reqDJ)
	if recDJ.Code != http.StatusOK {
		t.Fatalf("GET /dj status=%d, want 200", recDJ.Code)
	}

	reqFolders := httptest.NewRequest(http.MethodGet, "/api/dj/folders", nil)
	recFolders := httptest.NewRecorder()
	mux.ServeHTTP(recFolders, reqFolders)
	if recFolders.Code != http.StatusOK {
		t.Fatalf("GET /api/dj/folders unexpected status=%d body=%s", recFolders.Code, recFolders.Body.String())
	}

	ts := httptest.NewServer(mux)
	defer ts.Close()
	if !isPixelDJRunning(ts.URL) {
		t.Fatalf("expected isPixelDJRunning(%s) = true", ts.URL)
	}
}
