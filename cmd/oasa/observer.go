package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strconv"
	"time"

	oasalimits "onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/observer"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/server"
	"onlineaudiostreamarchiver/internal/streamfind"
)

// observerConfig holds the icecast-observer settings.
type observerConfig struct {
	enabled       bool
	retentionDays int
	servers       []observer.ServerSpec
}

func observerSettings(get func(string) string) (observerConfig, error) {
	var c observerConfig
	var err error
	if c.enabled, err = envBool(get, "OASA_OBSERVER", true); err != nil {
		return c, err
	}
	c.retentionDays = observer.DefaultRetentionDays
	if value := get("OASA_OBSERVER_RETENTION_DAYS"); value != "" {
		if c.retentionDays, err = strconv.Atoi(value); err != nil || c.retentionDays < 1 || c.retentionDays > 3650 {
			return c, errors.New("OASA_OBSERVER_RETENTION_DAYS must be a whole number of days from 1 to 3650")
		}
	}
	if c.servers, err = observer.ParseServerSpecs(get("OASA_SERVERS")); err != nil {
		return c, err
	}
	return c, nil
}

// startObserver declares the OASA_SERVERS servers and connects the observer
// to the server. It returns the polling service, or nil when OASA_OBSERVER
// is off.
func startObserver(ctx context.Context, cfg config, db *sql.DB, app *server.Server, manager *recorder.Manager) (*observer.Service, error) {
	// Synced on every start, also with an empty OASA_SERVERS, so that a
	// server removed from it is no longer marked declared and can be
	// removed in the interface.
	if err := observer.SyncServers(ctx, db, cfg.observer.servers, time.Now()); err != nil {
		return nil, err
	}
	if len(cfg.observer.servers) > 0 {
		log.Printf("%d servers declared in OASA_SERVERS are observed", len(cfg.observer.servers))
	}
	// The status pages are read with the stream finder's address rules: only
	// public addresses unless OASA_STREAM_FINDER_ALLOW_PRIVATE is on.
	fetcher := streamfind.NewFetcher(cfg.streamFinderPrivate)
	// The same per-host bucket (OASA_SCRAPE_RATE) as the stream finder and
	// the programme guide.
	fetcher.Hosts = app.Limits.Hosts()
	fetcher.OnBytes = app.Usage.InboundCounter("observer")
	global := func() string { return cfg.scraperUserAgent }
	control := &server.ObserverControl{GlobalUserAgent: global, CreateTitleOnlyStation: server.CreateTitleOnlyStation}
	if manager != nil {
		// Status-sourced metadata-only stations open no audio connection
		// while polling runs; with OASA_OBSERVER off they read the stream.
		manager.TitleSource = statusTitleSource(db, cfg.observer.enabled)
		control.StatusTitleMissing, control.StatusTitle = manager.StatusTitleMissing, manager.ObserveStatusTitle
	}
	if cfg.streamFinder {
		control.Getter = fetcher
	}
	app.Observer = control
	if !cfg.observer.enabled {
		return nil, nil
	}
	service := &observer.Service{DB: db, Getter: fetcher, GlobalUserAgent: global, RetentionDays: cfg.observer.retentionDays,
		Sink: &server.ObserverTitleSink{DB: db, Control: control}}
	if pool := app.Limits.Pool(oasalimits.PoolObserver); pool != nil {
		service.Pool = pool
	}
	control.Service = service
	return control.Service, nil
}

// statusTitleSource tells the recorder where a metadata-only station gets
// its titles. A station linked with title_source=status uses the status
// page (with the mount's last seen title) while polling runs and its
// server is enabled; otherwise it reads the stream.
func statusTitleSource(db *sql.DB, polling bool) func(context.Context, int64) (string, string, error) {
	return func(ctx context.Context, stationID int64) (string, string, error) {
		if !polling {
			return recorder.TitleSourceStream, "", nil
		}
		source, mountID, err := observer.StationTitleSource(ctx, db, stationID)
		if err != nil || source != "status" {
			return recorder.TitleSourceStream, "", err
		}
		mount, err := observer.GetMount(ctx, db, mountID)
		if err != nil {
			return recorder.TitleSourceStream, "", err
		}
		srv, err := observer.GetServer(ctx, db, mount.ServerID)
		if err != nil || !srv.Enabled {
			return recorder.TitleSourceStream, "", err
		}
		// A server whose last poll failed may be stale for up to the error
		// backoff (30 minutes): its last title is not used, and the station
		// reads the stream until a poll succeeds with a title.
		current := ""
		if mount.Online && srv.Failures == 0 && srv.LastError == "" {
			current = mount.Title
		}
		return recorder.TitleSourceStatus, current, nil
	}
}
