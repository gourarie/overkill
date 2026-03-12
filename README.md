<p align="center">
  <img src="assets/overkill.svg" width="128" height="128" alt="Overkill icon">
</p>

<h1 align="center">Overkill</h1>

<p align="center">
  An ephemeral browser that runs in a disposable QEMU/KVM virtual machine on Linux.
</p>

<p align="center">
  Inspired by <a href="https://github.com/rderaison/bromure">Bromure</a>, the macOS ephemeral browser.
</p>

---

Every browsing session starts from a clean slate — when you close the window, the VM and all its data are destroyed. Nothing persists: no cookies, no history, no cached files, no traces.

## Requirements

- Linux (x86_64 or aarch64)
- Go 1.21+ (build only)
- QEMU with KVM support
- FreeRDP 3 (`xfreerdp3`) for the default RDP display
- libX11 (build + runtime, for window icon)
- `xprop` (runtime, for window branding)

### Install dependencies

**Arch Linux:**
```bash
sudo pacman -S qemu-full freerdp xorg-xprop
```

**Debian/Ubuntu:**
```bash
sudo apt install qemu-system-x86 qemu-utils freerdp3-x11 x11-utils libx11-dev
```

**Fedora:**
```bash
sudo dnf install qemu-kvm qemu-img freerdp xprop libX11-devel
```

Ensure your user has access to `/dev/kvm`:
```bash
sudo usermod -aG kvm $USER
```

## Getting Started

```bash
# Build
go build -o overkill .

# Check dependencies
./overkill status

# Build the base image (downloads Alpine Linux + installs Chromium)
./overkill init

# Launch an ephemeral browser session
./overkill run
```

## Usage

### Commands

| Command | Description |
|---------|-------------|
| `overkill init` | Build the base VM image (Alpine Linux + Chromium) |
| `overkill run` | Launch a single ephemeral browser session |
| `overkill config` | Show or edit configuration |
| `overkill status` | Show status and check dependencies |
| `overkill reset` | Delete the base image |

### Run options

```bash
overkill run --home https://example.com   # Custom home page
overkill run --memory 4096                # 4 GB RAM
overkill run --cpus 4                     # 4 CPU cores
overkill run --dark                       # Force dark mode
overkill run --ad-block                   # Enable ad blocking
overkill run --warp                       # Enable Cloudflare WARP VPN
overkill run --display spice              # Use SPICE instead of RDP
overkill run --clipboard                  # Enable clipboard sharing
overkill run --no-audio                   # Disable audio
overkill run --cold                       # Force cold boot (skip snapshot restore)
```

### Configuration

Settings are stored in `~/.config/overkill/config.toml`:

```bash
overkill config --save     # Create default config
overkill config --edit     # Open in $EDITOR
overkill config            # Show current settings
```

Example config:

```toml
[vm]
cpu-count = 4
memory-mb = 4096
display-backend = "rdp"
enable-audio = true
enable-ad-blocking = true
home-page = "https://www.google.com"
keyboard-layout = "us"
```

### Environment variables

- `OVERKILL_DEBUG=1` — Enable verbose debug output

## How It Works

1. **Base image** — `overkill init` boots Alpine Linux in QEMU, installs Chromium, xrdp, and all dependencies, then saves the result as a qcow2 disk image with a snapshot for instant restore.

2. **Ephemeral sessions** — `overkill run` creates a qcow2 overlay backed by the base image (instant, zero-cost copy-on-write). The VM boots from this overlay. When the session ends, the overlay is deleted — all changes are lost.

3. **Display** — The VM runs xrdp in the guest. On the host, `xfreerdp3` connects with dynamic resolution support, so the browser resizes naturally with the window. SPICE (`remote-viewer`) is also supported as an alternative backend.

4. **Desktop integration** — `overkill init` installs a `.desktop` file and icon. The xfreerdp window's `WM_CLASS` and `_NET_WM_ICON` are set at runtime so the taskbar shows the overkill icon.

## Security

Each browser session runs in a fully isolated virtual machine:

- **Complete isolation** — malware and exploits are confined to the VM
- **No persistent state** — cookies, session tokens, and browsing data are destroyed on close
- **Clean environment** — every session starts from an identical base image
- **Network segmentation** — each VM has its own network stack

## Arch Linux

An AUR-style `PKGBUILD` is included for packaging:

```bash
makepkg -si
```

## Build Notes

This entire project was built in a single pair-programming session between a human and an AI. Some highlights from the process:

- **The VNC detour** — We initially built a custom VNC viewer in Go (raw RFB protocol, pixel-level rendering with ebiten). It worked, but desktop resize was fundamentally broken — `SetDesktopSize` isn't widely supported by VNC servers. After wrestling with it, we ripped it all out and switched to xrdp + xfreerdp3, which gave us native dynamic resolution for free.
- **Snapshot boot** — Cold-booting Alpine + Chromium takes ~30 seconds. We got it down to ~2 seconds by saving a QEMU VM state snapshot after the first boot and restoring it on subsequent runs. The tricky part was making sure the device topology (audio, serial, display) matched exactly between save and restore — any mismatch and QEMU refuses to load the state.
- **The icon rabbit hole** — Getting the overkill icon to show in the taskbar instead of xfreerdp's default turned into a surprisingly deep yak-shave. `WM_CLASS` changes via xprop were straightforward, but the taskbar uses `_NET_WM_ICON`, not the `.desktop` file icon. xprop can't set array properties larger than 64 elements. We ended up embedding a pre-rendered PNG in the binary and setting the X11 property via cgo + libX11 directly.
- **Serial console automation** — The base image build works by booting the Alpine ISO in QEMU and driving the entire installation through the serial console — sending commands, waiting for prompts, handling timeouts. It's fragile in the way all expect-style automation is, but it means zero manual intervention.

The whole thing is ~1500 lines of Go with no frameworks, just stdlib + cgo for the X11 icon bit.

## Author

- [Chen Gour-Arie](https://www.linkedin.com/in/chen-gour-arie/) (prompting)
- [Claude Opus 4.6](https://www.anthropic.com) (implementation)
