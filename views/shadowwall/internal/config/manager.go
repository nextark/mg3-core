package config

import "sync"

// Manager owns the running configuration and its SIGHUP reload semantics:
// a bad reload logs loud and keeps the running config (never blank the wall
// on a bad config — PLAN.md robustness rules). The generation counter lets
// the render loop notice a swap and re-layout.
type Manager struct {
	mu  sync.Mutex
	dir string
	cfg Config
	gen uint64
}

// NewManager loads dir once; the initial load must succeed (fail loud at
// startup — a running wall later degrades to "keep the old config").
func NewManager(dir string) (*Manager, error) {
	cfg, err := Load(dir)
	if err != nil {
		return nil, err
	}
	return &Manager{dir: dir, cfg: cfg, gen: 1}, nil
}

// Reload re-reads the config dir. On any error the running config stays
// and the error is returned for loud logging.
func (m *Manager) Reload() error {
	cfg, err := Load(m.dir)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg = cfg
	m.gen++
	return nil
}

// Current returns a copy of the running config and its generation.
func (m *Manager) Current() (Config, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg, m.gen
}

// Dir returns the config directory this manager reads.
func (m *Manager) Dir() string { return m.dir }
