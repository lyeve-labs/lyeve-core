package runtime

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/core/enginehost"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// settingsPlugin reads one setting and one credential of its own in Start.
type settingsPlugin struct {
	name     string
	startErr error
	host     core.Host
}

func (p *settingsPlugin) Name() string               { return p.name }
func (p *settingsPlugin) Stop(context.Context) error { return nil }

func (p *settingsPlugin) Start(_ context.Context, host core.Host) error {
	p.host = host
	p.read()
	return p.startErr
}

func (p *settingsPlugin) read() {
	p.host.Config().Strings(p.name + "_mode")
	core.Secret(p.host, p.name+"_api_key")
}

// ConfigSchema answers on an instance that was never started.
func (p *settingsPlugin) ConfigSchema() map[string]any {
	return map[string]any{"title": p.name}
}

// reloadingSettingsPlugin reads them again after each save.
type reloadingSettingsPlugin struct{ settingsPlugin }

func (p *reloadingSettingsPlugin) ReloadConfig(context.Context) error {
	p.read()
	return nil
}

// partlyReloadingPlugin reads two settings in Start and only one of them after
// a save. Its reload fails with reloadErr when it is set.
type partlyReloadingPlugin struct {
	settingsPlugin
	reloadErr error
}

func (p *partlyReloadingPlugin) ReloadConfig(context.Context) error {
	if p.reloadErr != nil {
		return p.reloadErr
	}
	p.host.Config().Strings(p.name + "_mode")
	return nil
}

// startSettingsPlugins starts the plugins on an engine host whose stored layer
// is already installed, the order boot uses.
func startSettingsPlugins(t *testing.T, plugins ...core.Plugin) *plugin.Activator {
	t.Helper()
	prev := config.SetActiveResolver(config.NewResolver(nil))
	t.Cleanup(func() { config.SetActiveResolver(prev) })
	config.ActiveResolver().SetAdminLayer(nil)

	core.ResetPluginRegistry()
	t.Cleanup(core.ResetPluginRegistry)
	names := make([]string, len(plugins))
	for i, p := range plugins {
		names[i] = p.Name()
		core.RegisterPluginWithCaps(p.Name(), func() core.Plugin { return p }, core.CapConfigSecret)
	}
	host := enginehost.NewHost(db.NoDatabase(), nil, &config.Config{}, hooks.NewRegistry(), "test")
	a := plugin.NewActivator(host, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.Resolve(granting(names), "")
	require.NoError(t, a.Start(context.Background()))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	return a
}

// A setting a plugin reads only in Start waits for the next start, and the
// configuration page has to say so. One the plugin reads again, on a request
// or in ReloadConfig, applies at once.
func TestPluginSettings_ReadOnlyInStartIsReportedAsReadAtStart(t *testing.T) {
	once := &settingsPlugin{name: "once"}
	later := &settingsPlugin{name: "later"}
	reloads := &reloadingSettingsPlugin{settingsPlugin{name: "reloads"}}
	broken := &reloadingSettingsPlugin{settingsPlugin{name: "broken", startErr: errors.New("unknown mode")}}
	startSettingsPlugins(t, once, later, reloads, broken)
	later.read()

	for name, want := range map[string]bool{
		"once":    true,
		"later":   false,
		"reloads": false,
		"broken":  true, // it is not running, so no save reaches it
	} {
		for _, key := range []string{name + "_mode", name + "_api_key"} {
			res := config.ActiveResolver().Resolve(key)
			assert.Equal(t, want, res.ReadAtStart, key)
			assert.True(t, res.Overridable, key)
			assert.Contains(t, config.ActiveResolver().ReadKeys(), res.Key)
		}
	}
}

// A plugin that reloads can still read a setting only in Start. A save of that
// one waits for the next start, and the page has to say so before anybody
// saves it. A reload that failed says nothing about which settings those are.
func TestPluginSettings_WhatAReloadSkipsIsReportedAsReadAtStart(t *testing.T) {
	startSettingsPlugins(t,
		&partlyReloadingPlugin{settingsPlugin: settingsPlugin{name: "partly"}},
		&partlyReloadingPlugin{settingsPlugin: settingsPlugin{name: "failing"}, reloadErr: errors.New("no such mode")},
	)
	for key, want := range map[string]bool{
		"partly_mode":     false,
		"partly_api_key":  true,
		"failing_mode":    false,
		"failing_api_key": false,
	} {
		assert.Equal(t, want, config.ActiveResolver().Resolve(key).ReadAtStart, key)
	}
}

// A plugin swapped on a running engine reads its settings in Start again, and
// they wait for the next start as they did the first time.
func TestPluginSettings_AReplacedPluginIsStillReportedAsReadAtStart(t *testing.T) {
	a := startSettingsPlugins(t, &settingsPlugin{name: "once"})
	_, err := a.ReloadPlugin(context.Background(), "once")
	require.NoError(t, err)
	assert.True(t, config.ActiveResolver().Resolve("once_mode").ReadAtStart)
}

// A wrong value can stop a plugin, and the schema that names the valid ones is
// what an operator needs then. A plugin nothing starts has no settings to show.
func TestPluginSettings_AFailedPluginStillDescribesItsSettings(t *testing.T) {
	a := startSettingsPlugins(t,
		&settingsPlugin{name: "running"},
		&settingsPlugin{name: "broken", startErr: errors.New("unknown mode")},
	)
	core.RegisterPluginWithCaps("unlisted", func() core.Plugin { return &settingsPlugin{name: "unlisted"} }, 0)

	assert.Equal(t, map[string]any{"title": "broken"}, a.PluginSchema("broken"))
	assert.Equal(t, []map[string]any{{"title": "broken"}, {"title": "running"}}, a.PluginSchemas())
	assert.Nil(t, a.PluginSchema("unlisted"))

	for _, s := range a.Status().Plugins {
		if s.Name == "broken" {
			assert.Equal(t, plugin.PhaseFailed, s.Phase, "describing a plugin does not start it")
		}
	}
}
