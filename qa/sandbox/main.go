package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

func main() {
	os.Exit(run())
}

func run() int {
	var (
		workDir     string
		telecineBin string
		controlPort int
	)

	flag.StringVar(&workDir, "work-dir", "", "Working directory for sandbox config, media, fixtures, and backups")
	flag.StringVar(&telecineBin, "telecine-bin", "./bin/telecine", "Path to compiled telecine binary")
	flag.IntVar(&controlPort, "control-port", 19090, "TCP port for the /_qa/* control HTTP server")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if strings.TrimSpace(workDir) == "" {
		tmp, err := os.MkdirTemp("", "telecine-qa-sandbox-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "sandbox: create temp work-dir: %v\n", err)
			return 1
		}
		workDir = tmp
	}

	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: resolve work-dir: %v\n", err)
		return 1
	}
	absBin, err := filepath.Abs(telecineBin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: resolve telecine-bin: %v\n", err)
		return 1
	}
	if _, err := os.Stat(absBin); err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: telecine binary %q not found: %v\n", absBin, err)
		return 1
	}

	mediaDir := filepath.Join(absWorkDir, "media")
	configDir := filepath.Join(absWorkDir, "config")
	fixturesDir := filepath.Join(absWorkDir, "fixtures")
	backupsDir := filepath.Join(absWorkDir, "backups")
	for _, dir := range []string{mediaDir, configDir, fixturesDir, backupsDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			fmt.Fprintf(os.Stderr, "sandbox: mkdir %q: %v\n", dir, err)
			return 1
		}
	}

	fixtures, err := GenerateMediaFixtures(ctx, fixturesDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: generate ffmpeg fixtures: %v\n", err)
		return 1
	}

	sabCompleteDir := filepath.Join(mediaDir, "downloads", "usenet", "complete")
	sabSrv, err := StartSABServer(sabCompleteDir, fixtures)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: start sabnzbd: %v\n", err)
		return 1
	}
	defer func() { _ = sabSrv.Close() }()

	qbitSaveDir := filepath.Join(mediaDir, "downloads", "torrents")
	qbitSrv, err := StartQBitServer(qbitSaveDir, fixtures)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: start qbittorrent: %v\n", err)
		return 1
	}
	defer func() { _ = qbitSrv.Close() }()

	indexerSrv, err := StartIndexerServer()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: start indexer: %v\n", err)
		return 1
	}
	defer func() { _ = indexerSrv.Close() }()

	metaSrv, err := StartMetadataServer()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: start metadata server: %v\n", err)
		return 1
	}
	defer func() { _ = metaSrv.Close() }()

	chaskiSrv, err := StartChaskiServer()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: start chaski webhook receiver: %v\n", err)
		return 1
	}
	defer func() { _ = chaskiSrv.Close() }()

	backups, err := GenerateAllBackups(ctx, BackupConfig{
		BackupsDir: backupsDir,
		MediaDir:   mediaDir,
		SABPort:    sabSrv.Port(),
		QBitPort:   qbitSrv.Port(),
		IndexerURL: indexerSrv.URL(),
		ChaskiURL:  chaskiSrv.URL(),
		PosterURL:  metaSrv.PosterURL,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: generate backup zips: %v\n", err)
		return 1
	}

	supervisor, err := NewTelecineSupervisor(SupervisorConfig{
		BinPath:     absBin,
		DataDir:     configDir,
		LogPath:     filepath.Join(absWorkDir, "telecine.log"),
		TMDBURL:     metaSrv.TMDBBaseURL(),
		SkyHookURL:  metaSrv.SkyHookBaseURL(),
		ControlPort: controlPort,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: init telecine supervisor: %v\n", err)
		return 1
	}
	if err := supervisor.Start(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: start telecine: %v\n", err)
		return 1
	}
	defer func() { _ = supervisor.Stop() }()
	if err := supervisor.DisableNetworkSubtitleProviders(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: %v\n", err)
		return 1
	}

	controlSrv, err := StartControlServer(ControlConfig{
		Port:       controlPort,
		MediaDir:   mediaDir,
		Backups:    backups,
		Fixtures:   fixtures,
		SAB:        sabSrv,
		QBit:       qbitSrv,
		Indexer:    indexerSrv,
		Chaski:     chaskiSrv,
		Supervisor: supervisor,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: start control server: %v\n", err)
		return 1
	}
	defer func() { _ = controlSrv.Close() }()

	ready, err := readyLine(controlSrv.State())
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox: %v\n", err)
		return 1
	}
	fmt.Println(ready)

	<-ctx.Done()
	return 0
}

// readyLine is the line the sandbox prints once it serves. It names only
// the control API: the rest of the state, the API key with it, is read
// from GET /_qa/state, so no log of the sandbox's output holds the key.
func readyLine(state SandboxState) (string, error) {
	b, err := json.Marshal(struct {
		ControlURL string `json:"controlUrl"`
	}{state.ControlURL})
	if err != nil {
		return "", fmt.Errorf("marshal READY: %w", err)
	}
	return "READY " + string(b), nil
}
