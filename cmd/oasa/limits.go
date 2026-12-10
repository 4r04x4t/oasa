package main

import (
	"context"
	"io"
	"log"

	"onlineaudiostreamarchiver/internal/archive"
	oasalimits "onlineaudiostreamarchiver/internal/limits"
)

// installLimits builds this run's pools and limiters from the settings.
// Applying saved settings restarts the run, so every pool and limiter picks
// up its new value then.
func installLimits(cfg config) *oasalimits.Registry {
	registry := oasalimits.New(cfg.rates)
	archive.SetFFmpegThreads(registry.Config().FFmpegThreads)
	archive.SetIndexGate(registry.Pool(oasalimits.PoolIndex))
	if cfg.rates.Normalized() != oasalimits.Defaults() {
		log.Printf("threads and rate limits: %+v", registry.Config())
	}
	return registry
}

// archiveThrottle limits Archive.org upload bodies to OASA_UPLOAD_KBPS.
func archiveThrottle(registry *oasalimits.Registry) func(context.Context, io.Reader) io.Reader {
	throttle := registry.UploadThrottle(oasalimits.ArchiveOrg)
	if throttle == nil {
		return nil
	}
	return throttle.Reader
}
