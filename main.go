package main

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"crypto/rand"
	"encoding/hex"
)

//go:embed assets/overkill.svg
var iconSVG []byte

//go:embed assets/overkill-32.png
var iconPNG []byte

const version = "1.0.0"

func randomID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func usage() {
	fmt.Printf(`overkill v%s — ephemeral browser in a disposable VM (Linux)

Usage:
  overkill init [--force]             Build the base VM image
  overkill run [options]              Launch an ephemeral browser session
  overkill config [--edit|--save]     Show or edit configuration
  overkill status                     Show status and check dependencies
  overkill reset [-y]                 Delete the base image
  overkill --help                     Show this help

Run options:
  --home URL          Home page URL
  --memory MB         Memory in MB (default: 2048)
  --cpus N            Number of CPUs
  --display MODE      Display: rdp (default) or spice
  --dark              Force dark mode
  --ad-block          Enable ad blocking
  --warp              Enable Cloudflare WARP VPN
  --no-audio          Disable audio
  --clipboard         Enable clipboard sharing
  --cold              Force cold boot (skip snapshot restore)

Environment:
  OVERKILL_DEBUG=1     Enable verbose debug output
`, version)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(0)
	}

	switch os.Args[1] {
	case "init":
		cmdInit()
	case "run":
		cmdRun()
	case "config":
		cmdConfig()
	case "status":
		cmdStatus()
	case "reset":
		cmdReset()
	case "--help", "-h", "help":
		usage()
	case "--version", "-V":
		fmt.Printf("overkill %s\n", version)
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", os.Args[1])
		usage()
		os.Exit(1)
	}
}

func cmdInit() {
	force := hasFlag("--force")
	cfg := loadConfig()

	if baseImageExists() && !force {
		fmt.Printf("Base image already exists at %s\n", baseImagePath())
		fmt.Println("Use --force to rebuild.")
		return
	}
	if force {
		deleteBaseImage()
	}

	fmt.Println("Building base image (Alpine Linux + Chromium)...")
	fmt.Printf("  Architecture: %s\n", hostArch())
	fmt.Printf("  Storage: %s\n", storageDir())
	fmt.Println()

	if err := createBaseImage(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	installDesktopEntry()
}

func cmdRun() {
	cfg := loadConfig()

	// CLI overrides
	if v := flagVal("--home"); v != "" {
		cfg.HomePage = v
	}
	if v := flagVal("--memory"); v != "" {
		fmt.Sscanf(v, "%d", &cfg.MemoryMB)
	}
	if v := flagVal("--cpus"); v != "" {
		fmt.Sscanf(v, "%d", &cfg.CPUCount)
	}
	if v := flagVal("--display"); v != "" {
		cfg.DisplayBackend = v
	}
	if hasFlag("--dark") {
		cfg.ForceDarkMode = true
	}
	if hasFlag("--ad-block") {
		cfg.EnableAdBlocking = true
	}
	if hasFlag("--warp") {
		cfg.EnableWarp = true
	}
	if hasFlag("--no-audio") {
		cfg.EnableAudio = false
	}
	if hasFlag("--clipboard") {
		cfg.EnableClipboard = true
	}

	if !baseImageExists() {
		fmt.Println("Base image missing or outdated — running init automatically...")
		deleteBaseImage()
		if err := createBaseImage(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "Auto-init failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Println()
	}

	sessionID := randomID()
	disk := newEphemeralDisk(sessionID)
	vm := newQemuVM(cfg, disk)

	// Use snapshot restore for instant boot if available
	if hasVMState() && !hasFlag("--cold") {
		vm.snapshot = true
		fmt.Println("Starting ephemeral browser session (instant restore)...")
	} else {
		if hasFlag("--cold") {
			fmt.Println("Starting ephemeral browser session (cold boot)...")
		} else {
			fmt.Println("Starting ephemeral browser session (no snapshot, cold boot)...")
			fmt.Println("  Tip: run 'overkill init' to create a snapshot for instant boot.")
		}
	}

	// Handle Ctrl+C
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	if err := vm.start(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("Session started. Close the window to end.")

	if cfg.DisplayBackend != "spice" {
		// RDP mode: wait for xrdp in guest, then launch xfreerdp3
		go func() {
			<-sigCh
			fmt.Println("\nStopping session...")
			vm.cleanup()
			os.Exit(0)
		}()

		// Monitor QEMU process; if it dies, exit
		go func() {
			vm.proc.Wait()
			vm.cleanup()
			fmt.Println("Session destroyed. All data wiped.")
			os.Exit(0)
		}()

		// Wait for RDP port to be reachable (xrdp in guest)
		rdpTimeout := 30 * time.Second
		if !vm.snapshot {
			rdpTimeout = 3 * time.Minute
		}
		if err := vm.waitForRDP(rdpTimeout); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			vm.cleanup()
			os.Exit(1)
		}

		viewer := launchXfreerdp(vm.rdpPort, cfg)
		if viewer == nil {
			vm.cleanup()
			os.Exit(1)
		}
		viewer.Wait()
		vm.cleanup()
		fmt.Println("Session destroyed. All data wiped.")
	} else {
		// SPICE mode
		time.Sleep(time.Second)
		viewer := vm.openViewer()

		done := make(chan struct{})
		go func() {
			if viewer != nil {
				viewer.Wait()
			} else {
				vm.proc.Wait()
			}
			close(done)
		}()

		select {
		case <-done:
		case <-sigCh:
			fmt.Println("\nStopping session...")
		}

		if viewer != nil && viewer.Process != nil {
			viewer.Process.Kill()
		}
		vm.cleanup()
		fmt.Println("Session destroyed. All data wiped.")
	}
}

func cmdConfig() {
	if hasFlag("--edit") {
		editor := os.Getenv("EDITOR")
		if editor == "" {
			editor = "nano"
		}
		path := configFilePath()
		if _, err := os.Stat(path); err != nil {
			cfg := loadConfig()
			saveConfig(cfg)
		}
		cmd := exec.Command(editor, path)
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.Run()
		return
	}

	if hasFlag("--save") {
		cfg := loadConfig()
		if err := saveConfig(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Config saved to %s\n", configFilePath())
		return
	}

	cfg := loadConfig()
	exists := "missing"
	if baseImageExists() {
		exists = "exists"
	}

	fmt.Printf("Config:     %s\n", configFilePath())
	fmt.Printf("Storage:    %s\n", storageDir())
	fmt.Printf("Base image: %s (%s)\n\n", baseImagePath(), exists)

	fmt.Println("Settings:")
	fmt.Printf("  arch:              %s\n", hostArch())
	fmt.Printf("  cpu-count:         %d\n", cfg.CPUCount)
	fmt.Printf("  memory-mb:         %d\n", cfg.MemoryMB)
	fmt.Printf("  display:           %dx%d @%dx\n", cfg.DisplayW, cfg.DisplayH, cfg.DisplayScale)
	fmt.Printf("  display-backend:   %s\n", cfg.DisplayBackend)
	fmt.Printf("  keyboard-layout:   %s\n", cfg.KeyboardLayout)
	fmt.Printf("  natural-scrolling: %v\n", cfg.NaturalScrolling)
	fmt.Printf("  locale:            %s\n", cfg.Locale)
	fmt.Printf("  home-page:         %s\n", cfg.HomePage)
	fmt.Printf("  audio:             %v\n", cfg.EnableAudio)
	fmt.Printf("  gpu:               %v\n", cfg.EnableGPU)
	fmt.Printf("  webgl:             %v\n", cfg.EnableWebGL)
	fmt.Printf("  ad-blocking:       %v\n", cfg.EnableAdBlocking)
	fmt.Printf("  warp:              %v\n", cfg.EnableWarp)
	fmt.Printf("  clipboard:         %v\n", cfg.EnableClipboard)
	fmt.Printf("  dark-mode:         %v\n", cfg.ForceDarkMode)
}

func cmdStatus() {
	fmt.Printf("Overkill v%s for Linux\n\n", version)

	deps := []struct {
		tool, desc string
	}{
		{qemuSystem(), "QEMU system emulator"},
		{"qemu-img", "QEMU disk image tool"},
		{"xfreerdp3", "FreeRDP3 client (freerdp)"},
		{"remote-viewer", "SPICE viewer (virt-viewer)"},
	}

	fmt.Println("Dependencies:")
	for _, d := range deps {
		path, err := exec.LookPath(d.tool)
		status := fmt.Sprintf("found (%s)", path)
		if err != nil {
			status = "MISSING"
		}
		fmt.Printf("  %-22s %-30s %s\n", d.tool, d.desc, status)
	}

	kvm := "available"
	if !hasKVM() {
		kvm = "NOT available"
	}
	fmt.Printf("  %-22s %-30s %s\n", "KVM", "Hardware acceleration", kvm)

	fmt.Println("\nBase image:")
	if baseImageExists() {
		info, _ := os.Stat(baseImagePath())
		if info != nil {
			fmt.Printf("  Path: %s\n", baseImagePath())
			fmt.Printf("  Size: %d MB\n", info.Size()/1e6)
		}
	} else {
		fmt.Println("  Not initialized. Run 'overkill init' to create it.")
	}
}

func cmdReset() {
	if !hasFlag("-y") && !hasFlag("--yes") {
		if _, err := os.Stat(baseImagePath()); err != nil {
			fmt.Println("No base image to delete.")
			return
		}
		fmt.Printf("Delete base image at %s? [y/N] ", baseImagePath())
		var resp string
		fmt.Scanln(&resp)
		if strings.ToLower(resp) != "y" {
			fmt.Println("Cancelled.")
			return
		}
	}
	deleteBaseImage()
}

func installDesktopEntry() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}

	// Find the overkill binary path
	exe, err := os.Executable()
	if err != nil {
		exe = "overkill"
	}

	// Install icon
	iconDir := filepath.Join(home, ".local", "share", "icons", "hicolor", "scalable", "apps")
	os.MkdirAll(iconDir, 0o755)
	os.WriteFile(filepath.Join(iconDir, "overkill.svg"), iconSVG, 0o644)

	// Install .desktop file
	appDir := filepath.Join(home, ".local", "share", "applications")
	os.MkdirAll(appDir, 0o755)
	desktop := fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=Overkill
Comment=Ephemeral browser in a disposable VM
Exec=%s run
Icon=overkill
StartupWMClass=overkill
Categories=Network;WebBrowser;
`, exe)
	os.WriteFile(filepath.Join(appDir, "overkill.desktop"), []byte(desktop), 0o644)

	fmt.Println("  Desktop entry installed (icon + .desktop file)")
}

func launchXfreerdp(rdpPort int, cfg VMConfig) *exec.Cmd {
	xfreerdp, err := exec.LookPath("xfreerdp3")
	if err != nil {
		xfreerdp, err = exec.LookPath("xfreerdp")
		if err != nil {
			fmt.Fprintln(os.Stderr, "Error: xfreerdp3 not found. Install freerdp.")
			return nil
		}
	}

	w, h := cfg.DisplayW, cfg.DisplayH
	if w == 0 {
		w = 1920
	}
	if h == 0 {
		h = 1080
	}

	args := []string{
		fmt.Sprintf("/v:127.0.0.1:%d", rdpPort),
		"/u:chrome", "/p:chrome",
		"/dynamic-resolution",
		fmt.Sprintf("/w:%d", w),
		fmt.Sprintf("/h:%d", h),
		"/bpp:32",
		"/network:lan",
		"/cert:ignore",
		"/audio-mode:0",
		"/gfx",
		"+clipboard",
		"/title:overkill",
	}

	if isDebug() {
		fmt.Fprintf(os.Stderr, "[DEBUG] xfreerdp: %s %s\n", xfreerdp, strings.Join(args, " "))
	}

	cmd := exec.Command(xfreerdp, args...)
	cmd.Stdin = nil
	if isDebug() {
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
	}

	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "Error starting xfreerdp: %v\n", err)
		return nil
	}

	// Change window WM_CLASS from "xfreerdp" to "overkill" so the
	// desktop environment picks up our .desktop file and icon.
	go setWindowClass(cmd.Process.Pid, "overkill", "overkill")

	return cmd
}

func setWindowClass(pid int, instance, class string) {
	xprop, err := exec.LookPath("xprop")
	if err != nil {
		return
	}

	// Wait for the xfreerdp window to appear, then change its WM_CLASS.
	// Search all windows for one with _NET_WM_PID matching our process.
	pidStr := fmt.Sprintf(" = %d", pid)
	for attempt := 0; attempt < 100; attempt++ {
		time.Sleep(100 * time.Millisecond)
		listOut, _ := exec.Command(xprop, "-root", "_NET_CLIENT_LIST").Output()
		parts := strings.SplitN(string(listOut), "#", 2)
		if len(parts) < 2 {
			continue
		}
		for _, tok := range strings.Split(parts[1], ",") {
			wid := strings.TrimSpace(tok)
			if wid == "" {
				continue
			}
			pidOut, _ := exec.Command(xprop, "-id", wid, "_NET_WM_PID").Output()
			if !strings.Contains(string(pidOut), pidStr) {
				continue
			}
			// Found our window — set WM_CLASS and icon
			exec.Command(xprop, "-id", wid,
				"-f", "WM_CLASS", "8s",
				"-set", "WM_CLASS", instance).Run()
			// Set _NET_WM_ICON so taskbar shows our icon
			if widNum, err := strconv.ParseUint(strings.TrimPrefix(wid, "0x"), 16, 64); err == nil {
				if err := setWindowIcon(widNum, iconPNG); err != nil && isDebug() {
					fmt.Fprintf(os.Stderr, "[DEBUG] setWindowIcon: %v\n", err)
				}
			}
			if isDebug() {
				fmt.Fprintf(os.Stderr, "[DEBUG] set WM_CLASS=%s and icon on %s\n", instance, wid)
			}
			return
		}
	}
}

// Flag helpers

func hasFlag(flag string) bool {
	for _, a := range os.Args[2:] {
		if a == flag {
			return true
		}
	}
	return false
}

func flagVal(flag string) string {
	for i, a := range os.Args[2:] {
		if a == flag && i+3 < len(os.Args) {
			return os.Args[i+3]
		}
		if strings.HasPrefix(a, flag+"=") {
			return strings.TrimPrefix(a, flag+"=")
		}
	}
	return ""
}
