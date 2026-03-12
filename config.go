package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

const imageVersion = "2"

// VMConfig holds all runtime configuration for a VM session.
type VMConfig struct {
	CPUCount    int    `toml:"cpu-count"`
	MemoryMB    int    `toml:"memory-mb"`
	DisplayW    int    `toml:"display-width"`
	DisplayH    int    `toml:"display-height"`
	DisplayScale int   `toml:"display-scale"`
	DisplayBackend string `toml:"display-backend"` // "spice" or "gtk"

	EnableAudio      bool `toml:"enable-audio"`
	EnableWarp       bool `toml:"enable-warp"`
	ForceDarkMode    bool `toml:"force-dark-mode"`
	EnableAdBlocking bool `toml:"enable-ad-blocking"`
	EnableGPU        bool `toml:"enable-gpu"`
	EnableWebGL      bool `toml:"enable-webgl"`
	EnableClipboard  bool `toml:"enable-clipboard"`

	KeyboardLayout   string `toml:"keyboard-layout"`
	NaturalScrolling bool   `toml:"natural-scrolling"`
	Locale           string `toml:"locale"`
	HomePage         string `toml:"home-page"`
}

type configFile struct {
	VM VMConfig `toml:"vm"`
}

func defaultConfig() VMConfig {
	cpus := runtime.NumCPU() / 2
	if cpus < 2 {
		cpus = 2
	}
	return VMConfig{
		CPUCount:       cpus,
		MemoryMB:       2048,
		DisplayW:       1920,
		DisplayH:       1080,
		DisplayScale:   1,
		DisplayBackend: "gtk",
		EnableAudio:    true,
		EnableGPU:      true,
		KeyboardLayout: detectKeyboardLayout(),
		NaturalScrolling: detectNaturalScrolling(),
		Locale:         detectLocale(),
		HomePage:       "https://www.google.com",
	}
}

func configDir() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "overkill")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "overkill")
}

func configFilePath() string {
	return filepath.Join(configDir(), "config.toml")
}

func storageDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "overkill")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "overkill")
}

func baseImagePath() string {
	return filepath.Join(storageDir(), "base.qcow2")
}

func versionFilePath() string {
	return filepath.Join(storageDir(), "image-version")
}

func vmStatePath() string {
	return filepath.Join(storageDir(), "vmstate.bin")
}

func hasVMState() bool {
	info, err := os.Stat(vmStatePath())
	return err == nil && info.Size() > 0
}

func baseImageExists() bool {
	if _, err := os.Stat(baseImagePath()); err != nil {
		return false
	}
	data, err := os.ReadFile(versionFilePath())
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(data)) == imageVersion
}

func hostArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return runtime.GOARCH
	}
}

func qemuSystem() string {
	return "qemu-system-" + hostArch()
}

func loadConfig() VMConfig {
	cfg := defaultConfig()
	path := configFilePath()

	data, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}

	var f configFile
	f.VM = cfg // pre-fill with defaults
	if err := toml.Unmarshal(data, &f); err != nil {
		return cfg
	}
	return f.VM
}

func saveConfig(cfg VMConfig) error {
	dir := configDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	content := fmt.Sprintf(`[vm]
cpu-count = %d
memory-mb = %d
display-width = %d
display-height = %d
display-scale = %d
display-backend = %q
enable-audio = %v
enable-warp = %v
force-dark-mode = %v
enable-ad-blocking = %v
enable-gpu = %v
enable-webgl = %v
enable-clipboard = %v
keyboard-layout = %q
natural-scrolling = %v
locale = %q
home-page = %q
`,
		cfg.CPUCount, cfg.MemoryMB, cfg.DisplayW, cfg.DisplayH,
		cfg.DisplayScale, cfg.DisplayBackend,
		cfg.EnableAudio, cfg.EnableWarp, cfg.ForceDarkMode,
		cfg.EnableAdBlocking, cfg.EnableGPU, cfg.EnableWebGL,
		cfg.EnableClipboard, cfg.KeyboardLayout, cfg.NaturalScrolling,
		cfg.Locale, cfg.HomePage,
	)
	return os.WriteFile(configFilePath(), []byte(content), 0o644)
}

// Auto-detection helpers

func detectKeyboardLayout() string {
	out, err := exec.Command("setxkbmap", "-query").Output()
	if err != nil {
		return "us"
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "layout:") {
			layout := strings.TrimSpace(strings.TrimPrefix(line, "layout:"))
			return strings.Split(layout, ",")[0]
		}
	}
	return "us"
}

func detectNaturalScrolling() bool {
	out, err := exec.Command("gsettings", "get",
		"org.gnome.desktop.peripherals.mouse", "natural-scroll").Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

func detectLocale() string {
	for _, v := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		val := os.Getenv(v)
		if val != "" && val != "C" && val != "POSIX" {
			return strings.Split(val, ".")[0]
		}
	}
	return "en_US"
}

func detectDarkMode() bool {
	out, err := exec.Command("gsettings", "get",
		"org.gnome.desktop.interface", "color-scheme").Output()
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(out)), "dark")
}

func isDebug() bool {
	return os.Getenv("OVERKILL_DEBUG") != ""
}

func hasPipewire() bool {
	err := exec.Command("pw-cli", "info", "0").Run()
	return err == nil
}

func hasPulseAudio() bool {
	err := exec.Command("pactl", "info").Run()
	return err == nil
}

func hasKVM() bool {
	_, err := os.Stat("/dev/kvm")
	return err == nil
}

func displayScaleStr() string {
	return strconv.Itoa(loadConfig().DisplayScale)
}
