package config

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()

	assert.Equal(t, "127.0.0.1", cfg.Server.Host)
	assert.Equal(t, "none", cfg.Runtime.DefaultNetworkMode)
	assert.Equal(t, 8080, cfg.Server.Port)
	assert.Equal(t, "docker", cfg.Runtime.Backend)
	assert.Equal(t, "guino/default:latest", cfg.Sandbox.DefaultImage)
	assert.Equal(t, 30*time.Minute, cfg.Sandbox.DefaultTimeout)
	assert.Equal(t, 100, cfg.Sandbox.MaxSandboxes)
	assert.Equal(t, int64(2<<30), cfg.Sandbox.DefaultMemory)
	assert.Positive(t, cfg.Sandbox.DefaultCPU)
	assert.Equal(t, "den.db", cfg.Store.Path)
	assert.Equal(t, false, cfg.Auth.Enabled)
	assert.Equal(t, "info", cfg.Log.Level)
}

func TestLoadFromYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	yamlContent := `
server:
  host: "127.0.0.1"
  port: 9090
runtime:
  backend: "docker"
sandbox:
  default_image: "custom:latest"
  max_sandboxes: 100
store:
  path: "/tmp/test.db"
auth:
  enabled: true
  api_keys:
    - "key-123"
    - "key-456"
log:
  level: "debug"
  format: "json"
`
	err := os.WriteFile(cfgPath, []byte(yamlContent), 0644)
	require.NoError(t, err)

	cfg, err := Load(cfgPath)
	require.NoError(t, err)

	assert.Equal(t, "127.0.0.1", cfg.Server.Host)
	assert.Equal(t, 9090, cfg.Server.Port)
	assert.Equal(t, "custom:latest", cfg.Sandbox.DefaultImage)
	assert.Equal(t, 100, cfg.Sandbox.MaxSandboxes)
	assert.Equal(t, "/tmp/test.db", cfg.Store.Path)
	assert.True(t, cfg.Auth.Enabled)
	assert.Len(t, cfg.Auth.APIKeys, 2)
	assert.Equal(t, "debug", cfg.Log.Level)
	assert.Equal(t, "json", cfg.Log.Format)
}

func TestLoadFromEnv(t *testing.T) {
	t.Setenv("DEN_SERVER__PORT", "7070")
	t.Setenv("DEN_LOG__LEVEL", "warn")

	cfg, err := Load("")
	require.NoError(t, err)

	assert.Equal(t, 7070, cfg.Server.Port)
	assert.Equal(t, "warn", cfg.Log.Level)
}

func TestLoadEmptyPath(t *testing.T) {
	cfg, err := Load("")
	require.NoError(t, err)

	// Should return defaults
	assert.Equal(t, 8080, cfg.Server.Port)
}

func TestLoadInvalidFile(t *testing.T) {
	_, err := Load("/nonexistent/path/config.yaml")
	assert.Error(t, err)
}

func TestValidate_DefaultNetworkModeEnum(t *testing.T) {
	for _, ok := range []string{"", "internal", "bridge", "none"} {
		c := DefaultConfig()
		c.Runtime.DefaultNetworkMode = ok
		assert.NoError(t, c.Validate(), "mode %q should be valid", ok)
	}
	for _, bad := range []string{"Bridge", "INTERNAL", "host", "garbage", " none"} {
		c := DefaultConfig()
		c.Runtime.DefaultNetworkMode = bad
		err := c.Validate()
		require.Error(t, err, "mode %q should be invalid", bad)
		assert.Contains(t, err.Error(), "default_network_mode")
	}
}

func TestValidate_PlatformOverride(t *testing.T) {
	c := DefaultConfig()
	c.Runtime.PlatformOverride = ""
	assert.NoError(t, c.Validate())

	c = DefaultConfig()
	c.Runtime.PlatformOverride = "linux-native-docker-co-resident"
	assert.NoError(t, c.Validate())

	for _, bad := range []string{"yes", "linux-native", "Linux-Native-Docker-Co-Resident", "true"} {
		c = DefaultConfig()
		c.Runtime.PlatformOverride = bad
		err := c.Validate()
		require.Error(t, err, "override %q should be invalid", bad)
		assert.Contains(t, err.Error(), "platform_override")
	}
}

func TestLoad_DefaultNetworkModeEnvOverride(t *testing.T) {
	t.Setenv("DEN_RUNTIME__DEFAULT_NETWORK_MODE", "none")
	cfg, err := Load("")
	require.NoError(t, err)
	assert.Equal(t, "none", cfg.Runtime.DefaultNetworkMode)
}

func TestWarnings(t *testing.T) {
	// docker_host set ⇒ inert advisory.
	c := DefaultConfig()
	c.Runtime.DockerHost = "tcp://somewhere:2375"
	c.Runtime.DefaultNetworkMode = "none" // suppress the internal advisory
	w := c.Warnings()
	require.NotEmpty(t, w)
	joined := ""
	for _, line := range w {
		joined += line + "\n"
	}
	assert.Contains(t, joined, "runtime.docker_host")
	assert.Contains(t, joined, "NO effect")

	// internal (default) ⇒ not-a-boundary advisory.
	c = DefaultConfig()
	c.Runtime.DockerHost = ""
	c.Runtime.DefaultNetworkMode = "" // "" ⇒ internal
	w = c.Warnings()
	require.NotEmpty(t, w)
	assert.Contains(t, w[0], "does NOT contain a sandbox")

	// none ⇒ no advisories at all.
	c = DefaultConfig()
	c.Runtime.DockerHost = ""
	c.Runtime.DefaultNetworkMode = "none"
	assert.Empty(t, c.Warnings())
}

func TestSandboxDNSMustBeIPv4(t *testing.T) {
	for _, dns := range [][]string{{"1.1.1.1", "172.31.0.2"}, nil} {
		cfg := DefaultConfig()
		cfg.Runtime.SandboxDNS = dns
		if err := cfg.Validate(); err != nil {
			t.Errorf("%v: %v", dns, err)
		}
	}
	for _, dns := range [][]string{{"dns.google"}, {"2606:4700::1111"}, {""}} {
		cfg := DefaultConfig()
		cfg.Runtime.SandboxDNS = dns
		if err := cfg.Validate(); err == nil {
			t.Errorf("%v: expected an error", dns)
		}
	}
}

// A state host or a gVisor host must run the desktop egress profile.
func TestStateAndOCIRuntimeRequireTheEgressProfile(t *testing.T) {
	for name, set := range map[string]func(*Config){
		"state bucket": func(c *Config) { c.Sandbox.State.Bucket = "machines" },
		"oci runtime":  func(c *Config) { c.Runtime.OCIRuntime = "runsc" },
	} {
		cfg := DefaultConfig()
		set(cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s without egress_profile desktop must be refused", name)
		}
		cfg.Runtime.EgressProfile = "desktop"
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s with desktop: %v", name, err)
		}
	}
	for _, prefix := range []string{"/p", "a/../b", `a\b`} {
		cfg := DefaultConfig()
		cfg.Sandbox.State.KeyPrefix = prefix
		if err := cfg.Validate(); err == nil {
			t.Errorf("key_prefix %q must be refused", prefix)
		}
	}
}

// 1800 without a unit is 1.8 microseconds.
func TestValidate_DefaultTimeoutNeedsAUnit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guino.yaml")
	for value, ok := range map[string]bool{"1800": false, "30m": true} {
		require.NoError(t, os.WriteFile(path, []byte("sandbox:\n  default_timeout: "+value+"\n"), 0o600))
		c, err := Load(path)
		if err == nil {
			err = c.Validate()
		}
		assert.Equal(t, ok, err == nil, "%s: %v", value, err)
	}
}

func TestUnknownSettingsAreNamed(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("guino.yaml", []byte("sever:\n  port: 1\nserver:\n  prot: 9000\n  port: 9001\nsandbox:\n  warm_pool_size: 2\n  default_timeout: 5m\n"), 0o600))
	t.Setenv("GUINO_AUTH__ENABLE", "true")
	t.Setenv("GUINO_URL", "http://localhost:8080") // read by the client commands

	r, w, err := os.Pipe()
	require.NoError(t, err)
	stderr := os.Stderr
	os.Stderr = w
	cfg, err := Load("")
	os.Stderr = stderr
	require.NoError(t, err)
	require.NoError(t, w.Close())
	out, err := io.ReadAll(r)
	require.NoError(t, err)

	assert.Equal(t, 9001, cfg.Server.Port)
	for _, name := range []string{"sever", "server.prot", "sandbox.warm_pool_size", "auth.enable"} {
		assert.Contains(t, string(out), "no setting "+name+";")
	}
	assert.Equal(t, 4, strings.Count(string(out), "Warning:"), string(out))
}

// The example must stay free of names that Guino does not know.
func TestExampleHasOnlyKnownSettings(t *testing.T) {
	k := koanf.New(".")
	require.NoError(t, k.Load(file.Provider("../../guino.example.yaml"), yaml.Parser()))
	assert.Empty(t, unknownSettings(k))
}

func TestDefaultCPU(t *testing.T) {
	assert.Equal(t, int64(1_000_000_000), defaultCPU(1))
	assert.Equal(t, int64(2_000_000_000), defaultCPU(2))
	assert.Equal(t, int64(2_000_000_000), defaultCPU(32))
}

// Zero is a choice, not a missing value: it must survive the defaults.
func TestLoad_ZeroLimitsMeanNone(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("guino.yaml", []byte("sandbox:\n  default_cpu: 0\n  default_memory: 0\n"), 0o600))
	cfg, err := Load("")
	require.NoError(t, err)
	assert.Zero(t, cfg.Sandbox.DefaultCPU)
	assert.Zero(t, cfg.Sandbox.DefaultMemory)

	require.NoError(t, os.Remove("guino.yaml"))
	t.Setenv("GUINO_SANDBOX__DEFAULT_CPU", "0")
	t.Setenv("GUINO_SANDBOX__DEFAULT_MEMORY", "0")
	cfg, err = Load("")
	require.NoError(t, err)
	assert.Zero(t, cfg.Sandbox.DefaultCPU)
	assert.Zero(t, cfg.Sandbox.DefaultMemory)
}

func TestDefaultsNotice(t *testing.T) {
	t.Chdir(t.TempDir())
	load := func() string {
		cfg, err := Load("")
		require.NoError(t, err)
		return cfg.DefaultsNotice()
	}
	both := load()
	assert.Contains(t, both, "server.host is 127.0.0.1")
	assert.Contains(t, both, "runtime.default_network_mode is none")
	assert.NotContains(t, both, "\n")

	// Setting a key silences its part, even with the default value.
	t.Setenv("GUINO_SERVER__HOST", "127.0.0.1")
	assert.NotContains(t, load(), "server.host is")
	require.NoError(t, os.WriteFile("guino.yaml", []byte("runtime:\n  default_network_mode: none\n"), 0o600))
	assert.Empty(t, load())
}
