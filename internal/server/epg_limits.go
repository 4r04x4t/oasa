package server

import (
	"context"
	"errors"
	"sync/atomic"

	"onlineaudiostreamarchiver/internal/limits"
)

// epgPerPass is how many web sources one pass refreshes: the usual 4, or
// more when OASA_EPG_PARALLEL allows more at once.
func (s *Server) epgPerPass() int {
	return max(epgRefreshPerPass, s.Limits.Pool(limits.PoolEPG).Workers())
}

// epgGroups keeps sources that share an XMLTV download (same address and
// User-Agent) in one group, in their original order, so the pass's
// download cache is used exactly as when sources were refreshed one by one.
func epgGroups(sources []epgSource) [][]epgSource {
	var groups [][]epgSource
	index := map[string]int{}
	for _, src := range sources {
		if src.Kind == "xmltv" {
			key := src.URL + "\x00" + src.UserAgent
			if i, ok := index[key]; ok {
				groups[i] = append(groups[i], src)
				continue
			}
			index[key] = len(groups)
		}
		groups = append(groups, []epgSource{src})
	}
	return groups
}

// refreshGroups runs the groups with at most OASA_EPG_PARALLEL at once.
// After an error no further group starts, so with one at a time it stops at
// the first error like the loop it replaced.
func (s *Server) refreshGroups(ctx context.Context, groups [][]epgSource, refresh func(epgSource) error) error {
	pool := s.Limits.Pool(limits.PoolEPG)
	errs := make([]error, len(groups))
	var failed atomic.Bool
	indexes := make([]int, len(groups))
	for i := range indexes {
		indexes[i] = i
	}
	parallelEach(pool.Workers(), indexes, func(i int) {
		if failed.Load() {
			return
		}
		release, err := pool.Acquire(ctx)
		if err != nil {
			errs[i] = err
			failed.Store(true)
			return
		}
		defer release()
		for _, src := range groups[i] {
			if err := refresh(src); err != nil {
				errs[i] = err
				failed.Store(true)
				return
			}
		}
	})
	return errors.Join(errs...)
}
