package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// EphemeralDisk manages a qcow2 overlay backed by the base image (copy-on-write).
type EphemeralDisk struct {
	sessionID   string
	overlayPath string
}

func newEphemeralDisk(sessionID string) *EphemeralDisk {
	dir := filepath.Join(os.TempDir(), "overkill")
	return &EphemeralDisk{
		sessionID:   sessionID,
		overlayPath: filepath.Join(dir, fmt.Sprintf("session-%s.qcow2", sessionID)),
	}
}

func (d *EphemeralDisk) create() error {
	dir := filepath.Dir(d.overlayPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	os.Remove(d.overlayPath)

	out, err := exec.Command("qemu-img", "create",
		"-f", "qcow2",
		"-b", baseImagePath(),
		"-F", "qcow2",
		d.overlayPath,
	).CombinedOutput()
	if err != nil {
		return fmt.Errorf("qemu-img create overlay: %s: %w", string(out), err)
	}
	return nil
}

func (d *EphemeralDisk) destroy() {
	os.Remove(d.overlayPath)
}

func (d *EphemeralDisk) divergedBytes() int64 {
	out, err := exec.Command("qemu-img", "info", "--output=json", d.overlayPath).Output()
	if err != nil {
		return 0
	}
	var info struct {
		ActualSize int64 `json:"actual-size"`
	}
	json.Unmarshal(out, &info)
	return info.ActualSize
}

// QemuVM manages a single QEMU virtual machine process.
type QemuVM struct {
	cfg         VMConfig
	disk        *EphemeralDisk
	proc        *exec.Cmd
	spiceSocket string
	vncSocket   string
	qmpSocket   string
	rdpPort     int  // host port forwarded to guest :3389 (xrdp)
	snapshot    bool // restore from saved VM state instead of cold boot
}

func findFreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port, nil
}

func newQemuVM(cfg VMConfig, disk *EphemeralDisk) *QemuVM {
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	sockDir := filepath.Join(runtimeDir, "overkill")
	os.MkdirAll(sockDir, 0o755)

	rdpPort, _ := findFreePort()

	return &QemuVM{
		cfg:         cfg,
		disk:        disk,
		spiceSocket: filepath.Join(sockDir, fmt.Sprintf("spice-%s.sock", disk.sessionID)),
		vncSocket:   filepath.Join(sockDir, fmt.Sprintf("vnc-%s.sock", disk.sessionID)),
		qmpSocket:   filepath.Join(sockDir, fmt.Sprintf("qmp-%s.sock", disk.sessionID)),
		rdpPort:     rdpPort,
	}
}

func (vm *QemuVM) buildArgs() []string {
	cfg := vm.cfg
	arch := hostArch()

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
		"-name", "Overkill",
		"-machine", machine,
		"-cpu", cpu,
		"-smp", strconv.Itoa(cfg.CPUCount),
		"-m", fmt.Sprintf("%dM", cfg.MemoryMB),
	}

	if hasKVM() {
		args = append(args[:1], append([]string{"-enable-kvm"}, args[1:]...)...)
	}

	if arch == "aarch64" {
		for _, p := range []string{
			"/usr/share/edk2/aarch64/QEMU_EFI.fd",
			"/usr/share/qemu-efi-aarch64/QEMU_EFI.fd",
		} {
			if _, err := os.Stat(p); err == nil {
				args = append(args, "-bios", p)
				break
			}
		}
	}

	// Storage
	args = append(args,
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=virtio,discard=unmap", vm.disk.overlayPath),
		"-boot", "c",
	)

	// Network — forward host rdpPort to guest :3389 (xrdp)
	netdev := "user,id=net0"
	if vm.rdpPort > 0 {
		netdev += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%d-:3389", vm.rdpPort)
	}
	args = append(args,
		"-netdev", netdev,
		"-device", "virtio-net-pci,netdev=net0",
	)

	// Display
	if cfg.DisplayBackend == "spice" {
		os.Remove(vm.spiceSocket)
		args = append(args,
			"-display", "none",
			"-vga", "qxl",
			"-spice", fmt.Sprintf("unix=on,addr=%s,disable-ticketing=on", vm.spiceSocket),
		)
	} else {
		os.Remove(vm.vncSocket)
		args = append(args,
			"-display", "none",
			"-vga", "virtio",
			"-vnc", fmt.Sprintf("unix:%s", vm.vncSocket),
		)
	}

	// Audio — always include the HDA device for migration compatibility,
	// but use "none" backend if no audio server is available.
	{
		backend := "none"
		if hasPipewire() {
			backend = "pipewire"
		} else if hasPulseAudio() {
			backend = "pa"
		}
		args = append(args,
			"-audiodev", fmt.Sprintf("%s,id=audio0", backend),
			"-device", "intel-hda",
			"-device", "hda-duplex,audiodev=audio0",
		)
	}

	// Input (SPICE and VNC handle input via their protocols)

	// Serial (backend only — the ISA UART is always present in q35/virt;
	// warm boot uses -serial stdio, so we must have the device here too
	// for migration state compatibility).
	args = append(args, "-serial", "null")

	// Misc
	args = append(args,
		"-device", "virtio-balloon-pci",
		"-device", "virtio-rng-pci",
	)

	// Clipboard via SPICE agent
	if cfg.EnableClipboard && cfg.DisplayBackend == "spice" {
		args = append(args,
			"-device", "virtio-serial-pci",
			"-chardev", "spicevmc,id=vdagent,name=vdagent",
			"-device", "virtserialport,chardev=vdagent,name=com.redhat.spice.0",
		)
	}

	// QMP control socket
	os.Remove(vm.qmpSocket)
	args = append(args,
		"-qmp", fmt.Sprintf("unix:%s,server,nowait", vm.qmpSocket),
	)

	// Snapshot restore: load saved VM state instead of booting
	if vm.snapshot {
		args = append(args,
			"-incoming", fmt.Sprintf("exec:cat %s", vmStatePath()),
		)
	}

	return args
}

func (vm *QemuVM) start() error {
	if err := vm.disk.create(); err != nil {
		return err
	}

	args := vm.buildArgs()
	if isDebug() {
		fmt.Fprintf(os.Stderr, "[DEBUG] QEMU: %s\n", strings.Join(args, " "))
	}

	vm.proc = exec.Command(args[0], args[1:]...)
	vm.proc.Stdin = nil
	if isDebug() {
		vm.proc.Stdout = os.Stderr
		vm.proc.Stderr = os.Stderr
	} else {
		vm.proc.Stdout = nil
		vm.proc.Stderr = nil
	}

	if err := vm.proc.Start(); err != nil {
		return fmt.Errorf("failed to start QEMU: %w", err)
	}

	// Wait for display socket
	socketTimeout := 10 * time.Second
	if vm.snapshot {
		socketTimeout = 30 * time.Second // migration load takes longer
	}
	if vm.cfg.DisplayBackend == "spice" {
		if err := vm.waitForSocket(vm.spiceSocket, socketTimeout); err != nil {
			vm.proc.Process.Kill()
			return err
		}
	} else {
		if err := vm.waitForSocket(vm.vncSocket, socketTimeout); err != nil {
			vm.proc.Process.Kill()
			return err
		}
	}

	// Resume VM after snapshot restore
	if vm.snapshot {
		if err := vm.qmpCont(); err != nil {
			vm.proc.Process.Kill()
			return fmt.Errorf("failed to resume VM: %w", err)
		}
	}

	return nil
}

func (vm *QemuVM) qmpCont() error {
	// Wait for QMP socket to be ready and incoming migration to complete,
	// then send "cont" to resume the VM.
	conn, err := net.DialTimeout("unix", vm.qmpSocket, 10*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()

	conn.SetDeadline(time.Now().Add(120 * time.Second))

	buf := make([]byte, 4096)
	// Read QMP greeting
	conn.Read(buf)
	// Negotiate
	conn.Write([]byte("{\"execute\":\"qmp_capabilities\"}\n"))
	conn.Read(buf)

	// Poll migration status until incoming is done
	for i := 0; i < 240; i++ {
		conn.Write([]byte("{\"execute\":\"query-migrate\"}\n"))
		n, err := conn.Read(buf)
		if err != nil {
			return err
		}
		resp := string(buf[:n])
		if strings.Contains(resp, "\"completed\"") {
			break
		}
		if strings.Contains(resp, "\"failed\"") {
			return fmt.Errorf("incoming migration failed")
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Resume
	conn.Write([]byte("{\"execute\":\"cont\"}\n"))
	conn.Read(buf)
	return nil
}

func (vm *QemuVM) waitForRDP(timeout time.Duration) error {
	addr := fmt.Sprintf("127.0.0.1:%d", vm.rdpPort)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			conn.Close()
			return nil
		}
		if vm.proc.ProcessState != nil {
			return fmt.Errorf("QEMU exited early (code %d)", vm.proc.ProcessState.ExitCode())
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for RDP on %s", addr)
}

func (vm *QemuVM) waitForSocket(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		if vm.proc.ProcessState != nil {
			return fmt.Errorf("QEMU exited early (code %d)", vm.proc.ProcessState.ExitCode())
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %s", path)
}

func (vm *QemuVM) openViewer() *exec.Cmd {
	if vm.cfg.DisplayBackend != "spice" {
		return nil
	}

	var viewer string
	for _, v := range []string{"remote-viewer", "virt-viewer"} {
		if _, err := exec.LookPath(v); err == nil {
			viewer = v
			break
		}
	}
	if viewer == "" {
		fmt.Println("Warning: no SPICE viewer found. Install virt-viewer.")
		fmt.Printf("Connect manually: remote-viewer spice+unix://%s\n", vm.spiceSocket)
		return nil
	}

	cmd := exec.Command(viewer,
		"--hotkeys=toggle-fullscreen=shift+f11",
		fmt.Sprintf("spice+unix://%s", vm.spiceSocket),
	)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Start()
	return cmd
}

func (vm *QemuVM) isRunning() bool {
	if vm.proc == nil || vm.proc.Process == nil {
		return false
	}
	// Check if process is still alive
	if vm.proc.ProcessState != nil {
		return false
	}
	// Try to get process state without blocking
	err := vm.proc.Process.Signal(os.Signal(nil))
	return err == nil
}

func (vm *QemuVM) stop() {
	if vm.proc == nil || vm.proc.Process == nil {
		return
	}

	// Try graceful shutdown via QMP
	if vm.qmpSend("system_powerdown") == nil {
		done := make(chan error, 1)
		go func() { done <- vm.proc.Wait() }()
		select {
		case <-done:
			return
		case <-time.After(10 * time.Second):
		}
	}

	// Force
	vm.proc.Process.Kill()
	vm.proc.Wait()
}

func (vm *QemuVM) cleanup() {
	vm.stop()
	vm.disk.destroy()
	os.Remove(vm.spiceSocket)
	os.Remove(vm.vncSocket)
	os.Remove(vm.qmpSocket)
}

func (vm *QemuVM) qmpSend(command string) error {
	conn, err := net.DialTimeout("unix", vm.qmpSocket, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()

	conn.SetDeadline(time.Now().Add(5 * time.Second))

	// Read greeting
	buf := make([]byte, 4096)
	conn.Read(buf)

	// Negotiate
	conn.Write([]byte(`{"execute":"qmp_capabilities"}` + "\n"))
	conn.Read(buf)

	// Send command
	conn.Write([]byte(fmt.Sprintf(`{"execute":"%s"}`, command) + "\n"))
	conn.Read(buf)

	return nil
}

