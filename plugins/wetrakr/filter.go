package main

import (
	"context"
	"strings"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

// libraryFilter 表示「排除的媒体库」——匹配媒体库 ID 或路径前缀。
type libraryFilter struct {
	ids   map[string]bool
	paths []string
}

func (f *libraryFilter) excluded(path, libraryID string) bool {
	if f == nil {
		return false
	}
	if libraryID != "" && f.ids[strings.ToLower(libraryID)] {
		return true
	}
	if path != "" {
		for _, p := range f.paths {
			if p != "" && strings.HasPrefix(strings.ToLower(path), strings.ToLower(p)) {
				return true
			}
		}
	}
	return false
}

func splitList(s string) []string {
	var out []string
	for _, line := range strings.FieldsFunc(s, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ';' || r == '，' || r == '；'
	}) {
		v := strings.TrimSpace(line)
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func (a *application) exclusionFor(ctx context.Context, cfg sdk.Config) *libraryFilter {
	entries := splitList(cfgString(cfg, "excludedLibraries", ""))
	if len(entries) == 0 {
		return &libraryFilter{}
	}
	a.exclMu.Lock()
	if a.exclCache != nil && time.Since(a.exclAt) < 5*time.Minute {
		f := a.exclCache
		a.exclMu.Unlock()
		return f
	}
	a.exclMu.Unlock()

	f := &libraryFilter{ids: map[string]bool{}}
	set := map[string]bool{}
	for _, e := range entries {
		set[strings.ToLower(e)] = true
	}
	emby := newEmbyClient(cfg)
	if emby != nil {
		libs, err := emby.listLibraries(ctx)
		if err == nil {
			for _, lib := range libs {
				match := set[strings.ToLower(strings.TrimSpace(lib.Name))]
				for _, id := range []string{lib.ItemID, lib.ID, lib.GUID} {
					if id != "" && set[strings.ToLower(id)] {
						match = true
					}
				}
				if !match {
					continue
				}
				for _, id := range []string{lib.ItemID, lib.ID, lib.GUID} {
					if id != "" {
						f.ids[strings.ToLower(id)] = true
					}
				}
				for _, loc := range lib.Locations {
					loc = strings.TrimSpace(loc)
					if loc != "" {
						f.paths = append(f.paths, loc)
					}
				}
			}
		}
	}

	a.exclMu.Lock()
	a.exclCache = f
	a.exclAt = time.Now()
	a.exclMu.Unlock()
	return f
}
