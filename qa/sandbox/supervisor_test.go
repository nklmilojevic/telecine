package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTelecineSupervisorPrematureExitDoesNotDeadlockStop(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "exit-immediately.sh")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write helper script: %v", err)
	}

	sup, err := NewTelecineSupervisor(SupervisorConfig{
		BinPath:    binPath,
		DataDir:    filepath.Join(dir, "data"),
		LogPath:    filepath.Join(dir, "telecine.log"),
		TMDBURL:    "http://127.0.0.1:1",
		SkyHookURL: "http://127.0.0.1:1",
	})
	if err != nil {
		t.Fatalf("NewTelecineSupervisor: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- sup.Start(context.Background())
	}()

	select {
	case startErr := <-done:
		if startErr == nil {
			t.Fatalf("expected Start to fail when child exits prematurely")
		}
		if !strings.Contains(startErr.Error(), "exited before /ping became ready") {
			t.Fatalf("unexpected Start error: %v", startErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("TelecineSupervisor.Start deadlocked in Stop after premature child exit")
	}

	if pid := sup.PID(); pid != 0 {
		t.Fatalf("expected PID 0 after failed Start, got %d", pid)
	}
	if err := sup.Stop(); err != nil {
		t.Fatalf("subsequent Stop returned error: %v", err)
	}
}

func TestQBitAdvanceMaterializesBeforePublishingCompletedState(t *testing.T) {
	t.Run("materialization failure leaves state unchanged", func(t *testing.T) {
		dir := t.TempDir()
		srv, err := StartQBitServer(filepath.Join(dir, "qbit"), &MediaFixtures{
			featurePath: filepath.Join(dir, "does-not-exist.mkv"),
			samplePath:  filepath.Join(dir, "does-not-exist-sample.mkv"),
		})
		if err != nil {
			t.Fatalf("StartQBitServer: %v", err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		resp, err := http.PostForm(srv.URL()+"/api/v2/torrents/add", url.Values{
			"category": {"movies"},
			"urls":     {"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Dune.2021.1080p"},
		})
		if err != nil {
			t.Fatalf("POST /api/v2/torrents/add: %v", err)
		}
		_ = resp.Body.Close()

		if _, err := srv.Advance(QBitAdvanceRequest{State: "uploading"}); err == nil {
			t.Fatalf("expected Advance to fail when fixture file is missing")
		}

		infoResp, err := http.Get(srv.URL() + "/api/v2/torrents/info")
		if err != nil {
			t.Fatalf("GET /api/v2/torrents/info: %v", err)
		}
		defer func() { _ = infoResp.Body.Close() }()

		var items []qbitItem
		if err := json.NewDecoder(infoResp.Body).Decode(&items); err != nil {
			t.Fatalf("decode torrents/info: %v", err)
		}
		if len(items) != 1 {
			t.Fatalf("expected 1 torrent item, got %d", len(items))
		}
		if items[0].State != "downloading" {
			t.Fatalf("expected state to remain downloading after failed materialization, got %q", items[0].State)
		}
	})

	t.Run("materialization success publishes completed state with files on disk", func(t *testing.T) {
		dir := t.TempDir()
		fixtureFile := filepath.Join(dir, "feature.mkv")
		payload := []byte("fake-mkv-payload-bytes")
		if err := os.WriteFile(fixtureFile, payload, 0o644); err != nil {
			t.Fatalf("write fixture file: %v", err)
		}

		srv, err := StartQBitServer(filepath.Join(dir, "qbit"), &MediaFixtures{
			featurePath: fixtureFile,
			samplePath:  fixtureFile,
		})
		if err != nil {
			t.Fatalf("StartQBitServer: %v", err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		resp, err := http.PostForm(srv.URL()+"/api/v2/torrents/add", url.Values{
			"category": {"movies"},
			"urls":     {"magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01&dn=Dune.2021.1080p"},
		})
		if err != nil {
			t.Fatalf("POST /api/v2/torrents/add: %v", err)
		}
		_ = resp.Body.Close()

		item, err := srv.Advance(QBitAdvanceRequest{State: "uploading"})
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if item.State != "uploading" || item.AmountLeft != 0 || item.Size != int64(len(payload)) {
			t.Fatalf("unexpected completed qbit item: %+v", item)
		}
		if _, err := os.Stat(filepath.Join(item.ContentPath, "Dune.2021.1080p.mkv")); err != nil {
			t.Fatalf("expected materialized MKV at %s: %v", item.ContentPath, err)
		}
	})
}

func TestSABAdvanceMaterializesBeforePublishingCompletedStatus(t *testing.T) {
	t.Run("materialization failure keeps item out of completed history", func(t *testing.T) {
		dir := t.TempDir()
		srv, err := StartSABServer(filepath.Join(dir, "sab"), &MediaFixtures{
			featurePath: filepath.Join(dir, "does-not-exist.mkv"),
			samplePath:  filepath.Join(dir, "does-not-exist-sample.mkv"),
		})
		if err != nil {
			t.Fatalf("StartSABServer: %v", err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		resp, err := http.Get(srv.URL() + "/api?mode=addurl&cat=movies&nzbname=Arrival.2016.1080p")
		if err != nil {
			t.Fatalf("GET addurl: %v", err)
		}
		_ = resp.Body.Close()

		if _, err := srv.Advance(SABAdvanceRequest{Status: "Completed"}); err == nil {
			t.Fatalf("expected Advance to fail when fixture file is missing")
		}

		histResp, err := http.Get(srv.URL() + "/api?mode=history")
		if err != nil {
			t.Fatalf("GET history: %v", err)
		}
		defer func() { _ = histResp.Body.Close() }()

		var hist struct {
			History struct {
				Slots []map[string]any `json:"slots"`
			} `json:"history"`
		}
		if err := json.NewDecoder(histResp.Body).Decode(&hist); err != nil {
			t.Fatalf("decode history: %v", err)
		}
		if len(hist.History.Slots) != 0 {
			t.Fatalf("expected empty history after failed materialization, got %+v", hist.History.Slots)
		}

		qResp, err := http.Get(srv.URL() + "/api?mode=queue")
		if err != nil {
			t.Fatalf("GET queue: %v", err)
		}
		defer func() { _ = qResp.Body.Close() }()

		var queue struct {
			Queue struct {
				Slots []struct {
					Status string `json:"status"`
				} `json:"slots"`
			} `json:"queue"`
		}
		if err := json.NewDecoder(qResp.Body).Decode(&queue); err != nil {
			t.Fatalf("decode queue: %v", err)
		}
		if len(queue.Queue.Slots) != 1 || queue.Queue.Slots[0].Status != "Downloading" {
			t.Fatalf("expected item to remain Downloading in queue, got %+v", queue.Queue.Slots)
		}
	})

	t.Run("materialization success publishes completed history with files on disk", func(t *testing.T) {
		dir := t.TempDir()
		fixtureFile := filepath.Join(dir, "feature.mkv")
		payload := []byte("fake-sab-mkv-payload")
		if err := os.WriteFile(fixtureFile, payload, 0o644); err != nil {
			t.Fatalf("write fixture file: %v", err)
		}

		srv, err := StartSABServer(filepath.Join(dir, "sab"), &MediaFixtures{
			featurePath: fixtureFile,
			samplePath:  fixtureFile,
		})
		if err != nil {
			t.Fatalf("StartSABServer: %v", err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		resp, err := http.Get(srv.URL() + "/api?mode=addurl&cat=movies&nzbname=Arrival.2016.1080p")
		if err != nil {
			t.Fatalf("GET addurl: %v", err)
		}
		_ = resp.Body.Close()

		item, err := srv.Advance(SABAdvanceRequest{Status: "Completed"})
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if item.Status != "Completed" || !item.InHistory || item.MBLeft != 0 || item.Bytes != int64(len(payload)) {
			t.Fatalf("unexpected completed sab item: %+v", item)
		}
		if _, err := os.Stat(filepath.Join(item.Storage, "Arrival.2016.1080p.mkv")); err != nil {
			t.Fatalf("expected materialized MKV at %s: %v", item.Storage, err)
		}
	})
}

// The offline proxy never takes a port the child is to listen on: those
// are numbers kept from listeners already closed, which the system may
// hand out again.
func TestTheOfflineProxyKeepsOffTheChildsPorts(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := taken.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v", taken.Addr())
	}
	port := addr.Port
	// The system hands the child's port out first.
	first := true
	listenLoopback = func() (net.Listener, error) {
		if first {
			first = false
			return taken, nil
		}
		return net.Listen("tcp", "127.0.0.1:0")
	}
	t.Cleanup(func() { listenLoopback = listenOnLoopback })
	proxy, stop, err := startRefusingProxy(port)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	u, err := url.Parse(proxy)
	if err != nil {
		t.Fatal(err)
	}
	if u.Port() == strconv.Itoa(port) {
		t.Fatalf("the proxy took the child's port %d", port)
	}
	// The port the proxy turned down is free again for the child.
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("the child's port is still held: %v", err)
	}
	_ = ln.Close()
}

// The offline proxy keeps off the control API's port too: the control
// server binds it only after the child is up.
func TestTheOfflineProxyKeepsOffTheControlPort(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := taken.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v", taken.Addr())
	}
	controlPort := addr.Port
	// The system hands the control port out first.
	first := true
	listenLoopback = func() (net.Listener, error) {
		if first {
			first = false
			return taken, nil
		}
		return net.Listen("tcp", "127.0.0.1:0")
	}
	t.Cleanup(func() { listenLoopback = listenOnLoopback })
	dir := t.TempDir()
	seen := filepath.Join(dir, "proxy")
	binPath := filepath.Join(dir, "record-proxy.sh")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\nprintf %s \"$HTTP_PROXY\" > \""+seen+"\"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sup, err := NewTelecineSupervisor(SupervisorConfig{
		BinPath:     binPath,
		DataDir:     filepath.Join(dir, "data"),
		LogPath:     filepath.Join(dir, "telecine.log"),
		TMDBURL:     "http://127.0.0.1:1",
		SkyHookURL:  "http://127.0.0.1:1",
		ControlPort: controlPort,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.Start(context.Background()); err == nil {
		t.Fatal("the recording child started")
	}
	t.Cleanup(func() { _ = sup.Stop() })
	b, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("the child did not record its proxy: %v", err)
	}
	u, err := url.Parse(string(b))
	if err != nil || u.Port() == "" {
		t.Fatalf("the child's proxy %q: %v", b, err)
	}
	if u.Port() == strconv.Itoa(controlPort) {
		t.Fatalf("the proxy took the control port %d", controlPort)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(controlPort)))
	if err != nil {
		t.Fatalf("the control port is still held: %v", err)
	}
	_ = ln.Close()
}
