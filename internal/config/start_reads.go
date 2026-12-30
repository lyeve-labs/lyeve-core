package config

import "sync"

// StartReads reads configuration for one plugin and tells what it reads while
// it starts from what it reads later. A plugin starts after the stored layer
// is installed, so without the distinction a setting it reads once in Start
// would be reported as one a save changes at once.
type StartReads struct {
	mu      sync.Mutex
	started bool
	keys    map[string]struct{}
}

// Get is Resolver.Get on the active resolver. Until Started it counts as a
// read at start.
func (s *StartReads) Get(key string) string {
	s.mu.Lock()
	starting := !s.started
	if starting {
		if s.keys == nil {
			s.keys = map[string]struct{}{}
		}
		s.keys[normalizeKey(key)] = struct{}{}
	}
	s.mu.Unlock()
	return ActiveResolver().get(key, starting)
}

// Started ends the start. reloads says the plugin is asked to read its
// configuration again after each save, so nothing it read so far is reported
// as waiting for a restart.
func (s *StartReads) Started(reloads bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = true
	if !reloads {
		return
	}
	r := ActiveResolver()
	for key := range s.keys {
		r.markRead(key, false)
	}
}
