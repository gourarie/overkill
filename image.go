package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	alpineVersion = "3.23"
	alpineRelease = "3.23.3"
)

func alpineArch() string {
	return hostArch()
}

func downloadFile(url, dest, desc string) error {
	fmt.Printf("  Downloading %s...\n", desc)

	resp, err := http.Get(url)
	if err != nil {
		return fmt.Errorf("download %s: %w", desc, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return fmt.Errorf("download %s: HTTP %d", desc, resp.StatusCode)
	}

	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()

	total := resp.ContentLength
	var downloaded int64
	buf := make([]byte, 32*1024)

	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				return err
			}
			downloaded += int64(n)
			if total > 0 {
				pct := downloaded * 100 / total
				fmt.Printf("\r  Downloading %s... %d%% (%.1f/%.1f MB)",
					desc, pct, float64(downloaded)/1e6, float64(total)/1e6)
			} else {
				fmt.Printf("\r  Downloading %s... %.1f MB", desc, float64(downloaded)/1e6)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	fmt.Println()
	return nil
}

func verifySHA256(path, expected string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return fmt.Errorf("checksum mismatch: expected %s, got %s", expected, actual)
	}
	return nil
}

func createBaseImage(cfg VMConfig) error {
	dir := storageDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	// Check dependencies
	for _, tool := range []string{qemuSystem(), "qemu-img"} {
		if _, err := exec.LookPath(tool); err != nil {
			return fmt.Errorf("%s not found — install qemu", tool)
		}
	}

	arch := alpineArch()
	baseURL := fmt.Sprintf("https://dl-cdn.alpinelinux.org/alpine/v%s/releases/%s", alpineVersion, arch)

	// Download Alpine virt ISO
	isoName := fmt.Sprintf("alpine-virt-%s-%s.iso", alpineRelease, arch)
	isoPath := dir + "/" + isoName
	checksumPath := isoPath + ".sha256"

	if _, err := os.Stat(isoPath); err != nil {
		// Download checksum
		checksumURL := fmt.Sprintf("%s/%s.sha256", baseURL, isoName)
		if err := downloadFile(checksumURL, checksumPath, isoName+".sha256"); err != nil {
			return err
		}
		data, err := os.ReadFile(checksumPath)
		if err != nil {
			return err
		}
		expectedHash := strings.Fields(strings.TrimSpace(string(data)))[0]

		// Download ISO
		if err := downloadFile(fmt.Sprintf("%s/%s", baseURL, isoName), isoPath, isoName); err != nil {
			return err
		}

		fmt.Println("  Verifying checksum...")
		if err := verifySHA256(isoPath, expectedHash); err != nil {
			os.Remove(isoPath)
			return err
		}
		os.Remove(checksumPath)
	} else {
		fmt.Printf("  Using cached %s\n", isoName)
	}

	// Create base qcow2 disk
	imgPath := baseImagePath()
	fmt.Println("  Creating 4GB qcow2 disk...")
	os.Remove(imgPath)
	if out, err := exec.Command("qemu-img", "create", "-f", "qcow2", imgPath, "4G").CombinedOutput(); err != nil {
		return fmt.Errorf("qemu-img create: %s: %w", string(out), err)
	}

	// Install Alpine via QEMU
	fmt.Println("  Booting Alpine installer (this may take a few minutes)...")
	if err := installAlpine(cfg, isoPath, imgPath); err != nil {
		return fmt.Errorf("installation failed: %w", err)
	}

	// Write version stamp
	if err := os.WriteFile(versionFilePath(), []byte(imageVersion), 0o644); err != nil {
		return err
	}

	// Clean up ISO
	os.Remove(isoPath)

	fmt.Println("  Base image created successfully!")
	if info, err := os.Stat(imgPath); err == nil {
		fmt.Printf("  Image: %s (%d MB)\n", imgPath, info.Size()/1e6)
	}

	// Warm boot to create a snapshot for instant startup
	fmt.Println()
	if err := warmBoot(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "  Warning: snapshot creation failed: %v\n", err)
		fmt.Println("  Browser will still work but boot will be slower (cold boot).")
	}

	return nil
}

func installerQemuArgs(cfg VMConfig, isoPath, diskPath string) []string {
	arch := hostArch()
	cpus := cfg.CPUCount
	if cpus < 2 {
		cpus = 2
	}

	machine := "q35"
	cpu := "max"
	if arch == "aarch64" {
		machine = "virt"
	}
	if hasKVM() {
		cpu = "host"
	}

	args := []string{
		qemuSystem(),
		"-machine", machine,
		"-cpu", cpu,
		"-smp", fmt.Sprintf("%d", cpus),
		"-m", "2G",
		"-display", "none",
		"-serial", "stdio",
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=virtio", diskPath),
		"-cdrom", isoPath,
		"-boot", "d",
		"-netdev", "user,id=net0",
		"-device", "virtio-net-pci,netdev=net0",
		"-device", "virtio-rng-pci",
	}

	if hasKVM() {
		args = append(args[:1], append([]string{"-enable-kvm"}, args[1:]...)...)
	}

	if arch == "aarch64" {
		for _, p := range []string{
			"/usr/share/edk2/aarch64/QEMU_EFI.fd",
			"/usr/share/qemu-efi-aarch64/QEMU_EFI.fd",
			"/usr/share/AAVMF/AAVMF_CODE.fd",
		} {
			if _, err := os.Stat(p); err == nil {
				args = append(args, "-bios", p)
				break
			}
		}
	}

	return args
}

// consoleReader reads raw chunks from QEMU's serial console.
// Uses raw byte reads instead of line-based scanning so we can
// match prompts like "login:" that don't end with a newline.
type consoleReader struct {
	chunks chan string
	done   chan struct{}
	buf    string // accumulated unmatched output
}

func newConsoleReader(r io.Reader) *consoleReader {
	cr := &consoleReader{
		chunks: make(chan string, 256),
		done:   make(chan struct{}),
	}
	go cr.readLoop(r)
	return cr
}

func (cr *consoleReader) readLoop(r io.Reader) {
	defer close(cr.done)
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			text := string(buf[:n])
			if isDebug() {
				fmt.Fprint(os.Stderr, text)
			}
			cr.chunks <- text
		}
		if err != nil {
			return
		}
	}
}

// waitFor blocks until the accumulated output contains marker, or timeout.
// The timeout resets on every chunk of output (activity = still working).
func (cr *consoleReader) waitFor(marker string, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		// Check if marker is already in accumulated buffer
		if strings.Contains(cr.buf, marker) {
			// Trim buffer up to and including the marker
			idx := strings.Index(cr.buf, marker)
			cr.buf = cr.buf[idx+len(marker):]
			return nil
		}

		select {
		case chunk, ok := <-cr.chunks:
			if !ok {
				return fmt.Errorf("console closed while waiting for %q", marker)
			}
			cr.buf += chunk
			// Keep buffer from growing unbounded
			if len(cr.buf) > 64*1024 {
				cr.buf = cr.buf[len(cr.buf)-32*1024:]
			}
			// Reset timeout on any activity
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(timeout)
		case <-timer.C:
			return fmt.Errorf("timed out waiting for %q", marker)
		}
	}
}

func installAlpine(cfg VMConfig, isoPath, diskPath string) error {
	args := installerQemuArgs(cfg, isoPath, diskPath)

	if isDebug() {
		fmt.Printf("  [DEBUG] %s\n", strings.Join(args, " "))
	}

	cmd := exec.Command(args[0], args[1:]...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if isDebug() {
		cmd.Stderr = os.Stderr
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start QEMU: %w", err)
	}

	console := newConsoleReader(stdout)

	// sendRaw writes a line to stdin without any marker.
	sendRaw := func(line string) {
		if isDebug() {
			fmt.Printf("  [DEBUG] >>> %s\n", line)
		}
		fmt.Fprintln(stdin, line)
	}

	// seq is a command counter used to generate unique markers
	// so we never match a stale prompt from echoed output.
	seq := 0

	// run sends a command (or multi-line block) and waits for a
	// unique completion marker. This prevents command pileup.
	//
	// The serial console echoes back our input, so a naive
	// `echo __MARKER__` would match its own echo before the
	// command actually runs. We split the marker string with
	// shell quoting: echo BRO''MURE_N echoes as literal
	// "BRO''MURE_N" (no match) but the shell outputs "BROMURE_N".
	run := func(block string, timeout time.Duration) error {
		seq++
		marker := fmt.Sprintf("BROMURE_%d", seq)
		lines := strings.Split(block, "\n")
		for _, line := range lines {
			sendRaw(line)
		}
		// Split the marker so the echo doesn't match:
		// echo BRO''MURE_N → shell sees BRO + '' + MURE_N → outputs BROMURE_N
		// but the raw echo contains BRO''MURE_N which != BROMURE_N
		sendRaw(fmt.Sprintf("echo BRO''MURE_%d", seq))
		return console.waitFor(marker, timeout)
	}

	// Wait for boot
	fmt.Println("  Waiting for Alpine to boot...")
	if err := console.waitFor("login:", 3*time.Minute); err != nil {
		cmd.Process.Kill()
		return err
	}

	fmt.Println("  Logging in...")
	sendRaw("root")
	if err := console.waitFor("~#", 30*time.Second); err != nil {
		cmd.Process.Kill()
		return err
	}

	// Bring up networking first (Alpine ISO doesn't auto-DHCP)
	// QEMU user-mode networking provides a DNS proxy at 10.0.2.3
	fmt.Println("  Configuring network...")
	if err := run("ifconfig eth0 up && udhcpc -i eth0", 30*time.Second); err != nil {
		cmd.Process.Kill()
		return fmt.Errorf("network setup failed: %w", err)
	}
	// Ensure DNS is configured (force QEMU's internal DNS proxy)
	if err := run("echo 'nameserver 10.0.2.3' > /etc/resolv.conf && cat /etc/resolv.conf && wget -q -O /dev/null --spider http://dl-cdn.alpinelinux.org/alpine/ && echo DNS_OK || echo DNS_FAIL", 30*time.Second); err != nil {
		cmd.Process.Kill()
		return fmt.Errorf("DNS setup failed: %w", err)
	}

	fmt.Println("  Running setup script...")
	scriptBlocks := setupScript(cfg)
	for _, block := range scriptBlocks {
		trimmed := strings.TrimSpace(block)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "SANDBOX_SETUP_DONE") {
			sendRaw(block)
			break
		}
		if strings.Contains(trimmed, "SANDBOX_SETUP_FAILED") {
			sendRaw(block)
			continue
		}
		if err := run(block, 15*time.Minute); err != nil {
			cmd.Process.Kill()
			return fmt.Errorf("setup timed out: %w", err)
		}
	}

	fmt.Println("  Waiting for setup to complete...")
	if err := console.waitFor("SANDBOX_SETUP_DONE", 2*time.Minute); err != nil {
		cmd.Process.Kill()
		return fmt.Errorf("setup did not complete: %w", err)
	}

	// Verify bootloader
	fmt.Println("  Verifying bootloader...")
	for _, block := range bootloaderScript() {
		trimmed := strings.TrimSpace(block)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "BOOTLOADER_DONE") {
			sendRaw(block)
			break
		}
		if err := run(block, 2*time.Minute); err != nil {
			break
		}
	}
	console.waitFor("BOOTLOADER_DONE", time.Minute)

	fmt.Println("  Shutting down installer...")
	sendRaw("poweroff")
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		cmd.Process.Kill()
		<-done
	}
	return nil
}

func setupScript(cfg VMConfig) []string {
	arch := alpineArch()
	_ = arch
	locale := cfg.Locale
	if locale == "" {
		locale = "en_US"
	}
	kbLayout := cfg.KeyboardLayout
	if kbLayout == "" {
		kbLayout = "us"
	}
	natScroll := "false"
	if cfg.NaturalScrolling {
		natScroll = "true"
	}
	scale := cfg.DisplayScale
	if scale < 1 {
		scale = 1
	}
	warpArch := "amd64"
	if hostArch() == "aarch64" {
		warpArch = "arm64"
	}

	return []string{
		// Retry wrapper
		`retry() { for i in 1 2 3; do "$@" && return 0; echo "RETRY $i/3: $*"; sleep 2; done; echo "SANDBOX_SETUP_FAILED: $*"; exit 1; }`,
		"",
		// Use Alpine's setup-disk to handle partitioning, formatting, and base install
		fmt.Sprintf("setup-apkrepos -c -1 https://dl-cdn.alpinelinux.org/alpine/v%s/main", alpineVersion),
		"setup-keymap us us",
		"setup-hostname localhost",
		`printf 'y\n' | setup-disk -m sys /dev/vda`,
		"",
		"# Mount installed system",
		"mount /dev/vda3 /mnt 2>/dev/null || mount /dev/vda2 /mnt 2>/dev/null || mount /dev/vda1 /mnt",
		"ls /mnt/etc/alpine-release || { echo 'SANDBOX_SETUP_FAILED: root not found'; exit 1; }",
		"mount /dev/vda1 /mnt/boot 2>/dev/null || true",
		"",
		"# Repos",
		fmt.Sprintf(`printf '%%s\n' 'https://dl-cdn.alpinelinux.org/alpine/v%s/main' 'https://dl-cdn.alpinelinux.org/alpine/v%s/community' > /mnt/etc/apk/repositories`, alpineVersion, alpineVersion),
		"",
		"# DNS + bind mounts",
		"cp /etc/resolv.conf /mnt/etc/resolv.conf",
		"mount -t proc proc /mnt/proc",
		"mount -t sysfs sys /mnt/sys",
		"mount --bind /dev /mnt/dev",
		"",
		"# Install packages",
		"retry chroot /mnt apk update",
		"retry chroot /mnt apk add chromium xorg-server xorgxrdp xinit mesa-dri-gallium mesa-egl mesa-gl mesa-gles mesa-gbm eudev dbus ttf-freefont ttf-dejavu font-noto-emoji font-liberation xf86-input-libinput xf86-input-evdev openbox xrandr xdotool setxkbmap pulseaudio pulseaudio-alsa alsa-utils alsa-plugins-pulse adwaita-icon-theme xrdp",
		"ls /mnt/usr/bin/chromium-browser && echo 'CHROMIUM_OK' || { echo 'SANDBOX_SETUP_FAILED: chromium'; exit 1; }",
		"",
		"# WARP deps + install",
		"retry chroot /mnt apk add gcompat libstdc++ ca-certificates nftables iproute2 glib nss nspr libgcc doas",
		fmt.Sprintf(`WARP_DEB=$(wget -qO- "https://pkg.cloudflareclient.com/dists/bookworm/main/binary-%s/Packages" | grep "^Filename:" | tail -1 | cut -d" " -f2)`, warpArch),
		`for i in 1 2 3; do wget -q "https://pkg.cloudflareclient.com/$WARP_DEB" -O /tmp/warp.deb && break; sleep 2; done`,
		"retry chroot /mnt apk add binutils",
		"cd /tmp && ar x warp.deb 2>/dev/null",
		"tar xf /tmp/data.tar.* -C /mnt 2>/dev/null || echo 'WARP_EXTRACT_FAILED'",
		"rm -f /tmp/warp.deb /tmp/data.tar.* /tmp/control.tar.* /tmp/debian-binary",
		"mkdir -p /mnt/var/lib/cloudflare-warp /mnt/var/log/cloudflare-warp",
		"",
		"# glibc resolver stub for WARP",
		"retry chroot /mnt apk add gcc musl-dev",
		`printf '#include <stddef.h>\nint __res_init(void) { return 0; }\nint res_init(void) { return 0; }\nint __res_nclose(void *s) { return 0; }\nint __res_ninit(void *s) { return 0; }\n' > /mnt/tmp/resolv_stub.c`,
		"chroot /mnt gcc -shared -o /usr/lib/libresolv_stub.so /tmp/resolv_stub.c",
		"rm -f /mnt/tmp/resolv_stub.c",
		"",
		"# Squid, dnsmasq, proxychains",
		"retry chroot /mnt apk add squid dnsmasq proxychains-ng",
		`printf '%s\n' '[ProxyList]' 'socks5 	127.0.0.1 40000' > /mnt/etc/proxychains/proxychains.conf`,
		"",
		"# Pi-hole ad blocking",
		"mkdir -p /mnt/etc/pihole /mnt/var/log/pihole /mnt/etc/dnsmasq.d",
		"for i in 1 2 3; do wget -qO /mnt/etc/pihole/gravity.list 'https://raw.githubusercontent.com/StevenBlack/hosts/master/hosts' && break; sleep 2; done",
		"touch /mnt/etc/pihole/local.list /mnt/etc/pihole/custom.list",
		`printf '%s\n' 'addn-hosts=/etc/pihole/gravity.list' 'addn-hosts=/etc/pihole/local.list' 'addn-hosts=/etc/pihole/custom.list' 'localise-queries' 'no-resolv' 'log-queries' 'log-facility=/var/log/pihole/pihole.log' 'log-async' 'cache-size=10000' 'server=1.1.1.1' 'server=1.0.0.1' 'domain-needed' 'expand-hosts' 'bogus-priv' 'except-interface=nonexisting' > /mnt/etc/dnsmasq.d/pihole.conf`,
		"",
		"# Chromium policies",
		"mkdir -p /mnt/etc/chromium/policies/managed",
		`printf '%s\n' '{' '  "HighEfficiencyModeEnabled": true,' '  "MemorySaverModeSavings": 1,' '  "URLBlocklist": ["file://*"],' '  "UserAgentReduction": "default",' '  "CommandLineFlagSecurityWarningsEnabled": false' '}' > /mnt/etc/chromium/policies/managed/overkill.json`,
		"",
		"# Squid config",
		`printf '%s\n' 'dns_nameservers 127.0.0.1' 'forwarded_for off' 'http_port 127.0.0.1:3128' 'acl blocked_ip dst 0.0.0.0/32' 'acl all src 0.0.0.0/0' 'http_access deny blocked_ip' 'http_access allow all' 'cache_mem 32 MB' 'maximum_object_size_in_memory 512 KB' 'cache deny all' 'max_filedescriptors 4096' 'memory_pools off' 'memory_pools_limit none' > /mnt/etc/squid/squid.conf`,
		"",
		"# Network tuning",
		`printf '%s\n' 'net.core.somaxconn=1024' 'net.core.netdev_max_backlog=2000' 'net.core.rmem_max=16777216' 'net.core.wmem_max=16777216' 'net.core.default_qdisc=fq' 'net.ipv4.tcp_rmem=4096 87380 16777216' 'net.ipv4.tcp_wmem=4096 65536 16777216' 'net.ipv4.tcp_max_syn_backlog=2048' 'net.ipv4.tcp_tw_reuse=1' 'net.ipv4.ip_local_port_range=1024 65535' 'net.ipv4.tcp_fin_timeout=15' 'net.ipv4.tcp_max_tw_buckets=16384' 'net.ipv4.tcp_fastopen=3' 'net.ipv4.tcp_slow_start_after_idle=0' 'net.ipv4.tcp_mtu_probing=1' 'net.ipv4.tcp_notsent_lowat=16384' 'net.ipv4.tcp_congestion_control=bbr' 'net.nf_conntrack_max=32768' > /mnt/etc/sysctl.d/99-overkill.conf`,
		"",
		"# Locale",
		fmt.Sprintf(`printf '%%s\n' 'export LANG=%s.UTF-8' 'export LC_ALL=%s.UTF-8' 'export LD_PRELOAD=/usr/lib/libresolv_stub.so' > /mnt/etc/profile.d/locale.sh`, locale, locale),
		"",
		"# Users",
		`chroot /mnt sh -c 'echo "root:" | chpasswd'`,
		"chroot /mnt adduser -D -s /bin/sh chrome",
		`chroot /mnt sh -c 'echo "chrome:chrome" | chpasswd'`,
		"chroot /mnt addgroup chrome video",
		"chroot /mnt addgroup chrome render",
		"chroot /mnt addgroup chrome input",
		"chroot /mnt addgroup chrome audio",
		`printf '%s\n' 'permit nopass chrome as root cmd poweroff' 'permit nopass chrome as root cmd warp-cli' > /mnt/etc/doas.d/chrome.conf`,
		"",
		"# Switch from mdev to eudev for proper input device detection",
		"chroot /mnt rc-update del mdev sysinit 2>/dev/null || true",
		"chroot /mnt rc-update del hwdrivers sysinit 2>/dev/null || true",
		"chroot /mnt rc-update add udev sysinit",
		"chroot /mnt rc-update add udev-trigger sysinit",
		"chroot /mnt rc-update add udev-settle sysinit",
		"chroot /mnt rc-update add dmesg sysinit",
		"chroot /mnt rc-update add networking boot",
		"chroot /mnt rc-update add dbus default",
		"chroot /mnt rc-update add xrdp default",
		"chroot /mnt rc-update add xrdp-sesman default",
		"",
		"# Network",
		`printf '%s\n' 'auto lo' 'iface lo inet loopback' '' 'auto eth0' 'iface eth0 inet dhcp' > /mnt/etc/network/interfaces`,
		"",
		"# Auto-login",
		"sed -i 's|^tty1::.*|tty1::respawn:/bin/login -f chrome|' /mnt/etc/inittab",
		"echo 'ttyS0::respawn:/bin/login -f root' >> /mnt/etc/inittab",
		"",
		"# Udev rules for DRI + input devices",
		"mkdir -p /mnt/etc/udev/rules.d",
		`printf '%s\n' 'SUBSYSTEM=="drm", KERNEL=="renderD*", GROUP="render", MODE="0666"' 'SUBSYSTEM=="drm", KERNEL=="card*", GROUP="video", MODE="0666"' 'SUBSYSTEM=="input", KERNEL=="event*", GROUP="input", MODE="0660"' 'SUBSYSTEM=="input", KERNEL=="mice", GROUP="input", MODE="0660"' 'SUBSYSTEM=="input", KERNEL=="mouse*", GROUP="input", MODE="0660"' > /mnt/etc/udev/rules.d/70-overkill.rules`,
		"",
		"# Cursor + Xorg",
		"mkdir -p /mnt/usr/share/icons/default",
		`printf '%s\n' '[Icon Theme]' 'Inherits=Adwaita' > /mnt/usr/share/icons/default/index.theme`,
		"mkdir -p /mnt/etc/X11/xorg.conf.d",
		`printf '%s\n' 'Section "Device"' '  Identifier "default"' '  Driver "modesetting"' 'EndSection' '' 'Section "ServerFlags"' '  Option "DRI2" "true"' '  Option "AutoAddDevices" "true"' '  Option "AutoEnableDevices" "true"' '  Option "AllowEmptyInput" "false"' 'EndSection' > /mnt/etc/X11/xorg.conf.d/10-device.conf`,
		fmt.Sprintf(`printf '%%s\n' 'Section "InputClass"' '  Identifier "evdev-all"' '  MatchDevicePath "/dev/input/event*"' '  Driver "libinput"' 'EndSection' '' 'Section "InputClass"' '  Identifier "keyboard-layout"' '  MatchIsKeyboard "on"' '  Option "XkbLayout" "%s"' 'EndSection' '' 'Section "InputClass"' '  Identifier "pointer"' '  MatchIsPointer "on"' '  Option "NaturalScrolling" "%s"' 'EndSection' > /mnt/etc/X11/xorg.conf.d/20-input.conf`, kbLayout, natScroll),
		`printf '%s\n' 'allowed_users=anybody' 'needs_root_rights=yes' > /mnt/etc/X11/Xwrapper.config`,
		"",
		"# Resize watcher — applies preferred mode when it changes",
		`printf '#!/bin/sh\nOUTPUT=$(xrandr 2>/dev/null | grep " connected" | cut -d" " -f1 | head -1)\n[ -z "$OUTPUT" ] && OUTPUT="Virtual-1"\nLAST=""\nwhile true; do\n  PREF=$(xrandr 2>/dev/null | grep -A50 "^$OUTPUT " | grep "+" | head -1 | sed "s/^ *//" | cut -d" " -f1)\n  CUR=$(xrandr 2>/dev/null | grep "^$OUTPUT " | grep -o "[0-9]*x[0-9]*+" | head -1 | tr -d "+")\n  if [ -n "$PREF" ] && [ "$PREF" != "$CUR" ] && [ "$PREF" != "$LAST" ]; then\n    xrandr --output "$OUTPUT" --mode "$PREF" 2>/dev/null && LAST="$PREF"\n  fi\n  sleep 0.5\ndone\n' > /mnt/usr/local/bin/resize-watcher.sh`,
		"chmod +x /mnt/usr/local/bin/resize-watcher.sh",
		"",
		"# xinitrc (fallback for VNC/startx mode)",
		fmt.Sprintf(`printf '%%s\n' '#!/bin/sh' 'export XCURSOR_SIZE=%d' 'export XCURSOR_THEME=Adwaita' 'echo "Xcursor.size: %d" | xrdb -merge' '/usr/local/bin/resize-watcher.sh &' 'openbox &' 'pulseaudio --start --exit-idle-time=-1 2>/dev/null' 'sleep 0.5' 'xset s off -dpms 2>/dev/null' 'xset s noblank 2>/dev/null' 'for i in $(seq 1 20); do [ -f /tmp/overkill/chrome-ready ] && break; sleep 0.2; done' 'EXTRA_FLAGS=' 'CHROME_URL=' '[ -f /tmp/overkill/chrome-env ] && . /tmp/overkill/chrome-env' 'chromium-browser --no-first-run --start-maximized --force-device-scale-factor=%d --use-gl=angle --use-angle=gl --ignore-gpu-blocklist --enable-gpu-rasterization --enable-smooth-scrolling --enable-zero-copy --disable-vulkan --in-process-gpu --lang=en-US $EXTRA_FLAGS $CHROME_URL' 'doas poweroff' > /mnt/home/chrome/.xinitrc`,
			scale*24, scale*24, scale),
		"chroot /mnt chown chrome:chrome /home/chrome/.xinitrc",
		"",
		"# Openbox config",
		"mkdir -p /mnt/home/chrome/.config/openbox /mnt/home/chrome/.cache/openbox/sessions",
		`cat > /mnt/home/chrome/.config/openbox/rc.xml << 'OBRC'
<?xml version="1.0" encoding="UTF-8"?>
<openbox_config xmlns="http://openbox.org/3.4/rc">
  <resistance><strength>10</strength><screen_edge_strength>20</screen_edge_strength></resistance>
  <focus><focusNew>yes</focusNew><followMouse>yes</followMouse><raiseOnFocus>yes</raiseOnFocus></focus>
  <placement><policy>Smart</policy></placement>
  <theme><name>Clearlooks</name><titleLayout></titleLayout></theme>
  <desktops><number>1</number></desktops>
  <keyboard/>
  <mouse/>
  <applications>
    <application class="*"><decor>no</decor><maximized>true</maximized></application>
  </applications>
</openbox_config>
OBRC`,
		`cat > /mnt/home/chrome/.config/openbox/menu.xml << 'OBMENU'
<?xml version="1.0" encoding="UTF-8"?>
<openbox_menu xmlns="http://openbox.org/3.4/rc">
  <menu id="root-menu" label="Menu">
    <item label="Logout"><action name="Execute"><command>doas poweroff</command></action></item>
  </menu>
</openbox_menu>
OBMENU`,
		"mkdir -p /mnt/home/chrome/.config/chromium/Default",
		`printf '%s\n' '{"browser":{"custom_chrome_frame":false,"has_seen_welcome_page":true},"dns_prefetching":{"enabled":true},"profile":{"content_settings":{"exceptions":{"cookies":{"*,*":{"setting":1}}}}}}' > /mnt/home/chrome/.config/chromium/Default/Preferences`,
		"touch '/mnt/home/chrome/.config/chromium/First Run'",
		"chroot /mnt chown -R chrome:chrome /home/chrome/.config /home/chrome/.cache",
		"",
		"# xrdp session script — launched when RDP client connects",
		fmt.Sprintf(`printf '%%s\n' '#!/bin/sh' 'export XCURSOR_SIZE=%d' 'export XCURSOR_THEME=Adwaita' 'echo "Xcursor.size: %d" | xrdb -merge' '/usr/local/bin/resize-watcher.sh &' 'openbox &' 'pulseaudio --start --exit-idle-time=-1 2>/dev/null' 'sleep 0.3' 'xset s off -dpms 2>/dev/null' 'xset s noblank 2>/dev/null' 'EXTRA_FLAGS=' 'CHROME_URL=' '[ -f /tmp/overkill/chrome-env ] && . /tmp/overkill/chrome-env' 'chromium-browser --no-first-run --start-maximized --force-device-scale-factor=%d --use-gl=angle --use-angle=gl --ignore-gpu-blocklist --enable-gpu-rasterization --enable-smooth-scrolling --enable-zero-copy --disable-vulkan --in-process-gpu --lang=en-US $EXTRA_FLAGS $CHROME_URL' 'doas poweroff' > /mnt/etc/xrdp/startwm.sh`,
			scale*24, scale*24, scale),
		"chmod +x /mnt/etc/xrdp/startwm.sh",
		"",
		"# xrdp config — skip login screen, auto-start Xorg session",
		`sed -i 's/^security_layer=.*/security_layer=rdp/' /mnt/etc/xrdp/xrdp.ini 2>/dev/null || true`,
		`sed -i 's/^crypt_level=.*/crypt_level=none/' /mnt/etc/xrdp/xrdp.ini 2>/dev/null || true`,
		`sed -i 's/^autorun=.*/autorun=Xorg/' /mnt/etc/xrdp/xrdp.ini 2>/dev/null || true`,
		// Hide the login window completely — set its dimensions to 0
		`sed -i 's/^ls_width=.*/ls_width=0/' /mnt/etc/xrdp/xrdp.ini 2>/dev/null || true`,
		`sed -i 's/^ls_height=.*/ls_height=0/' /mnt/etc/xrdp/xrdp.ini 2>/dev/null || true`,
		"",
		"# No auto-start X on console (xrdp handles sessions)",
		`printf '%s\n' '# xrdp handles graphical sessions' > /mnt/home/chrome/.profile`,
		"chroot /mnt chown chrome:chrome /home/chrome/.profile",
		"",
		"# Disable console blanking",
		"EXTCFG=$(find /mnt/boot -name 'extlinux.conf' 2>/dev/null | head -1) && [ -n \"$EXTCFG\" ] && sed -i 's/APPEND /APPEND consoleblank=0 /' \"$EXTCFG\" && echo EXTLINUX_PATCHED || echo EXTLINUX_NOT_FOUND",
		"",
		"# Modules",
		`printf '%s\n' 'virtio_gpu' 'virtio_snd' 'tcp_bbr' 'tun' 'nf_tables' >> /mnt/etc/modules`,
		`printf '%s\n' 'net.ipv4.conf.all.src_valid_mark=1' 'net.ipv6.conf.all.disable_ipv6=0' > /mnt/etc/sysctl.d/warp.conf`,
		"",
		"# Unmount",
		"umount /mnt/dev",
		"umount /mnt/sys",
		"umount /mnt/proc",
		"umount /mnt/boot 2>/dev/null || true",
		"umount /mnt",
		"",
		"echo SANDBOX_SETUP_DONE",
	}
}

func bootloaderScript() []string {
	if hostArch() == "aarch64" {
		return []string{"echo BOOTLOADER_DONE"}
	}
	return []string{
		"mount /dev/vda2 /mnt 2>/dev/null || true",
		"mount /dev/vda1 /mnt/boot 2>/dev/null || true",
		"find /mnt/boot -name 'extlinux.conf' 2>/dev/null | head -1 | xargs -r cat | head -5 && echo 'BOOTLOADER_OK' || echo 'WARN: no bootloader config found'",
		"umount /mnt/boot 2>/dev/null || true",
		"umount /mnt 2>/dev/null || true",
		"echo BOOTLOADER_DONE",
	}
}

// qmpConn is a minimal QMP client for warm boot state saving.
type qmpConn struct {
	conn net.Conn
	dec  *json.Decoder
}

func dialQMP(path string, timeout time.Duration) (*qmpConn, error) {
	deadline := time.Now().Add(timeout)
	var conn net.Conn
	var err error
	for time.Now().Before(deadline) {
		conn, err = net.DialTimeout("unix", path, 2*time.Second)
		if err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		return nil, err
	}

	q := &qmpConn{conn: conn, dec: json.NewDecoder(conn)}

	// Read greeting
	var greeting map[string]interface{}
	q.dec.Decode(&greeting)

	// Negotiate capabilities
	q.execute("qmp_capabilities", nil)

	return q, nil
}

func (q *qmpConn) execute(command string, args map[string]interface{}) (map[string]interface{}, error) {
	msg := map[string]interface{}{"execute": command}
	if args != nil {
		msg["arguments"] = args
	}
	data, _ := json.Marshal(msg)
	data = append(data, '\n')
	q.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := q.conn.Write(data); err != nil {
		return nil, err
	}

	// Read responses, skipping events until we get a "return" or "error"
	for {
		q.conn.SetReadDeadline(time.Now().Add(120 * time.Second))
		var resp map[string]interface{}
		if err := q.dec.Decode(&resp); err != nil {
			return nil, err
		}
		if _, ok := resp["return"]; ok {
			return resp, nil
		}
		if errVal, ok := resp["error"]; ok {
			return nil, fmt.Errorf("QMP error: %v", errVal)
		}
		// Skip events ({"event": ...})
	}
}

func (q *qmpConn) close() {
	q.conn.Close()
}

// warmBoot boots the base image, waits for the browser to be ready,
// and saves the full VM state to an external file for instant restore.
func warmBoot(cfg VMConfig) error {
	fmt.Println("  Creating snapshot for instant boot...")

	sockDir := filepath.Join(os.TempDir(), "overkill-warmboot")
	os.MkdirAll(sockDir, 0o755)
	defer os.RemoveAll(sockDir)

	qmpSock := filepath.Join(sockDir, "qmp.sock")
	vncSock := filepath.Join(sockDir, "vnc.sock")

	// Build QEMU args matching normal run (device tree must be identical for migration).
	// We create a fake VM to reuse buildArgs, then swap drive path and add serial.
	fakeDisk := &EphemeralDisk{overlayPath: baseImagePath()}
	tmpVM := newQemuVM(cfg, fakeDisk)

	// Override socket paths for warm boot
	tmpVM.vncSocket = vncSock
	tmpVM.qmpSocket = qmpSock
	tmpVM.spiceSocket = filepath.Join(sockDir, "spice.sock")

	args := tmpVM.buildArgs()

	// Replace -serial null with -serial stdio for interactive console.
	// buildArgs adds "-serial null"; warm boot needs stdio for the same device.
	// Also replace the audio backend with "none" — the real PA/PipeWire
	// backend can block QEMU's I/O loop and suppress serial output.
	for i, arg := range args {
		if arg == "-serial" && i+1 < len(args) && args[i+1] == "null" {
			args[i+1] = "stdio"
		}
		if arg == "-audiodev" && i+1 < len(args) {
			// Replace "pa,id=audio0" or "pipewire,id=audio0" with "none,id=audio0"
			parts := strings.SplitN(args[i+1], ",", 2)
			if len(parts) == 2 {
				args[i+1] = "none," + parts[1]
			}
		}
	}

	if isDebug() {
		fmt.Fprintf(os.Stderr, "[DEBUG] warm boot: %s\n", strings.Join(args, " "))
	}

	cmd := exec.Command(args[0], args[1:]...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if isDebug() {
		cmd.Stderr = os.Stderr
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("warm boot: failed to start QEMU: %w", err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()

	console := newConsoleReader(stdout)

	sendRaw := func(line string) {
		if isDebug() {
			fmt.Printf("  [DEBUG] warm>>> %s\n", line)
		}
		fmt.Fprintln(stdin, line)
	}

	seq := 0
	run := func(block string, timeout time.Duration) error {
		seq++
		marker := fmt.Sprintf("WARMUP_%d", seq)
		for _, line := range strings.Split(block, "\n") {
			sendRaw(line)
		}
		sendRaw(fmt.Sprintf("echo WARM''UP_%d", seq))
		return console.waitFor(marker, timeout)
	}

	// Wait for root shell on serial (ttyS0).
	// With VGA virtio, kernel output goes to VGA not serial, so the serial
	// is silent for the entire boot. We need a long idle timeout.
	fmt.Println("  Warm boot: waiting for VM to boot...")
	if err := console.waitFor("~#", 4*time.Minute); err != nil {
		// Auto-login shell may have exited; try logging in at the prompt
		sendRaw("root")
		if err2 := console.waitFor("~#", 30*time.Second); err2 != nil {
			return fmt.Errorf("warm boot: waiting for shell: %w", err)
		}
	}

	// Write chrome-env so Chromium opens the configured home page
	homeURL := cfg.HomePage
	if homeURL == "" {
		homeURL = "https://www.google.com"
	}

	extraFlags := ""
	if cfg.ForceDarkMode {
		extraFlags += " --force-dark-mode --enable-features=WebUIDarkMode"
	}

	fmt.Println("  Warm boot: configuring browser...")
	if err := run(fmt.Sprintf("mkdir -p /tmp/overkill && printf 'CHROME_URL=\"%s\"\\nEXTRA_FLAGS=\"%s\"\\n' > /tmp/overkill/chrome-env && touch /tmp/overkill/chrome-ready",
		homeURL, extraFlags), 10*time.Second); err != nil {
		return fmt.Errorf("warm boot: writing chrome-env: %w", err)
	}

	// Wait for xrdp to be listening on port 3389.
	fmt.Println("  Warm boot: waiting for xrdp to be ready...")
	sendRaw("for i in $(seq 1 120); do ss -tln 2>/dev/null | grep -q ':3389' && echo XRDP_READY && break; sleep 1; done")
	if err := console.waitFor("XRDP_READY", 3*time.Minute); err != nil {
		return fmt.Errorf("warm boot: waiting for xrdp: %w", err)
	}

	// Give services a moment to stabilize
	time.Sleep(2 * time.Second)

	// Connect to QMP and save VM state
	fmt.Println("  Warm boot: saving VM state...")
	qmp, err := dialQMP(qmpSock, 10*time.Second)
	if err != nil {
		return fmt.Errorf("warm boot: QMP connect: %w", err)
	}
	defer qmp.close()

	// Pause VM
	if _, err := qmp.execute("stop", nil); err != nil {
		return fmt.Errorf("warm boot: stop VM: %w", err)
	}

	// Start migration to file
	statePath := vmStatePath()
	os.Remove(statePath)
	uri := fmt.Sprintf("exec:cat > %s", statePath)
	if _, err := qmp.execute("migrate", map[string]interface{}{
		"uri": uri,
	}); err != nil {
		return fmt.Errorf("warm boot: migrate: %w", err)
	}

	// Poll until migration completes
	for {
		resp, err := qmp.execute("query-migrate", nil)
		if err != nil {
			return fmt.Errorf("warm boot: query-migrate: %w", err)
		}
		if ret, ok := resp["return"].(map[string]interface{}); ok {
			status, _ := ret["status"].(string)
			if status == "completed" {
				break
			}
			if status == "failed" {
				return fmt.Errorf("warm boot: migration failed")
			}
		}
		time.Sleep(500 * time.Millisecond)
	}

	fmt.Println("  Snapshot saved!")
	if info, err := os.Stat(statePath); err == nil {
		fmt.Printf("  State file: %s (%d MB)\n", statePath, info.Size()/1e6)
	}
	return nil
}

func deleteBaseImage() {
	os.Remove(baseImagePath())
	os.Remove(versionFilePath())
	os.Remove(vmStatePath())
	fmt.Println("  Base image deleted.")
}
