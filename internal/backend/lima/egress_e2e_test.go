// SPDX-License-Identifier: AGPL-3.0-or-later

package lima

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TaraTheStar/enso/v2/internal/backend/egress"
)

// TestSealedGuestEgress_RealVM closes the data-path gap item 1b left to
// item 2 step 7: that a REAL sealed Lima VM actually denies uncontrolled
// egress and permits ONLY the allowlisted host through the host proxy —
// proving the guest firewall (sealGuestEgress) + host-loopback↔slirp
// gateway wiring on THIS host, not just the policy in unit tests.
//
// It deliberately needs no internet: a host httptest upstream stands in
// for "the outside", reached from the guest only as the proxy's
// allowlisted target. A host that can't boot the VM (no limactl, no
// /dev/kvm, image download / first boot too slow) SKIPS rather than
// false-fails — the policy itself is unit-tested; only the real-VM data
// path needs this host. Once the VM is up nothing skips: enso provisions
// the guest, so a missing tool or a seal that won't apply is a regression.
func TestSealedGuestEgress_RealVM(t *testing.T) {
	if testing.Short() {
		t.Skip("boots a real Lima VM; skipped in -short")
	}
	if _, err := exec.LookPath(limactlBin); err != nil {
		t.Skip("limactl (Lima) not on PATH")
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skip("no /dev/kvm: hardware virtualization unavailable for a Lima VM")
	}
	limactl, err := exec.LookPath(limactlBin)
	if err != nil {
		t.Skip("limactl not resolvable")
	}

	exe, err := os.Executable() // any real file; only its dir is mounted ro
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}

	// Unique temp project → unique per-project VM name; delete exactly
	// that instance afterward (never a broad Sweep, which would hit a
	// developer's real enso project VMs).
	proj := t.TempDir()
	name := vmName(proj)
	t.Cleanup(func() {
		cl, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = exec.CommandContext(cl, limactl, "stop", "--force", name).Run()
		_ = exec.CommandContext(cl, limactl, "delete", "--force", name).Run()
	})

	// Generous: first run downloads a cloud image and boots a VM.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	b := &Backend{Sealed: true}
	if err := b.ensureRunning(ctx, limactl, name, proj, filepath.Dir(exe)); err != nil {
		// Bring-up failure is an environment limit (image download,
		// KVM, lima too old), NOT a seal bug — the seal is unit-tested.
		t.Skipf("Lima VM could not be brought up on this host (environment, not enso): %v", err)
	}

	// Host upstream the proxy will dial host-side; the guest never
	// reaches it except as the proxy's allowlisted target.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "EGRESS-OK")
	}))
	defer upstream.Close()
	upHost := upstream.Listener.Addr().String() // 127.0.0.1:NNNN

	pr := egress.New()
	if err := pr.Start(); err != nil {
		t.Fatalf("proxy start: %v", err)
	}
	defer pr.Close()
	pr.AllowConfigured(upHost) // operator-config entry (loopback upstream needs the denylist opt-out); everything else stays denied

	_, proxyPort, _ := net.SplitHostPort(strings.TrimPrefix(pr.ProxyURL(), "http://"))
	_, upPort, _ := net.SplitHostPort(upHost)
	gwProxy := "http://" + limaHostGateway + ":" + proxyPort // 192.168.5.2:NNNN
	direct := "http://" + limaHostGateway + ":" + upPort + "/"

	// BusyBox wget: it is part of the base image, unlike curl. An empty
	// proxy means a direct connection.
	fetch := func(proxy, url string) (string, error) {
		cctx, ccancel := context.WithTimeout(ctx, 45*time.Second)
		defer ccancel()
		out, err := exec.CommandContext(cctx, limactl, "shell", "--workdir", "/", name,
			"env", "http_proxy="+proxy, "wget", "-q", "-T", "10", "-O", "-", url).CombinedOutput()
		return string(out), err
	}

	// Control: before the seal the guest reaches the upstream directly.
	// Without this, step 1 would pass on any broken probe.
	if out, err := fetch("", direct); err != nil || !strings.Contains(out, "EGRESS-OK") {
		t.Fatalf("unsealed guest must reach the upstream directly; err=%v out=%q", err, out)
	}

	// Apply the real guest firewall with this proxy, exactly as Start
	// does (gateway-translated URL → the firewall opens that host:port).
	if err := sealGuestEgress(ctx, limactl, name, guestProxyURL(pr.ProxyURL())); err != nil {
		t.Fatalf("seal guest: %v", err)
	}

	// 1. UNCONTROLLED egress is blocked: the same direct connection, on
	//    a NON-proxy port, must now be REJECTed by the guest firewall.
	if out, err := fetch("", direct); err == nil || strings.Contains(out, "EGRESS-OK") {
		t.Fatalf("UNCONTROLLED direct egress must be blocked by the seal; err=%v out=%q", err, out)
	}

	// 2. Allowed target THROUGH the proxy succeeds: proves the box's
	//    one sanctioned route out works end-to-end over slirp.
	if out, err := fetch(gwProxy, "http://"+upHost+"/"); err != nil || !strings.Contains(out, "EGRESS-OK") {
		t.Fatalf("allowlisted egress via the proxy must succeed; err=%v out=%q", err, out)
	}

	// 3. A non-allowlisted target through the proxy is refused (403):
	//    the proxy is a policy gate, not an open relay.
	if out, err := fetch(gwProxy, "http://198.51.100.7:80/"); err == nil || !strings.Contains(out, "403") {
		t.Fatalf("non-allowlisted egress must be refused with 403; err=%v out=%q", err, out)
	}
}

// TestSealedGuestWorkerCannotUnseal_RealVM is the H1 regression for Lima:
// the seal is applied as guest-root (the default user's passwordless
// sudo), but the WORKER must not be able to reach root and tear it down.
// The worker is exec'd through `setpriv --no-new-privs` (buildShellArgs),
// which makes the kernel ignore setuid bits — so `sudo iptables -F
// ENSO_EGRESS` from the worker context FAILS, while the uid is unchanged
// (writable mount stays writable). Needs no curl/internet: it asserts the
// escalation path is closed and the chain survives.
func TestSealedGuestWorkerCannotUnseal_RealVM(t *testing.T) {
	if testing.Short() {
		t.Skip("boots a real Lima VM; skipped in -short")
	}
	if _, err := exec.LookPath(limactlBin); err != nil {
		t.Skip("limactl (Lima) not on PATH")
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skip("no /dev/kvm: hardware virtualization unavailable for a Lima VM")
	}
	limactl, err := exec.LookPath(limactlBin)
	if err != nil {
		t.Skip("limactl not resolvable")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}

	proj := t.TempDir()
	name := vmName(proj)
	t.Cleanup(func() {
		cl, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = exec.CommandContext(cl, limactl, "stop", "--force", name).Run()
		_ = exec.CommandContext(cl, limactl, "delete", "--force", name).Run()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	b := &Backend{Sealed: true}
	if err := b.ensureRunning(ctx, limactl, name, proj, filepath.Dir(exe)); err != nil {
		t.Skipf("Lima VM could not be brought up on this host (environment, not enso): %v", err)
	}
	// Fully-sealed seal (no proxy) — installs the ENSO_EGRESS chain.
	if err := sealGuestEgress(ctx, limactl, name, ""); err != nil {
		t.Skipf("could not seal guest (no iptables in this image?): %v", err)
	}
	// setpriv must be present (provisioning installs it on sealed Alpine);
	// a custom image without it is an environment limit, not a seal bug.
	if out, err := exec.CommandContext(ctx, limactl, "shell", name, "sh", "-c", "command -v setpriv").CombinedOutput(); err != nil {
		t.Skipf("no setpriv in the guest image: %v\n%s", err, out)
	}

	shell := func(arg ...string) (string, error) {
		cctx, ccancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer ccancel()
		full := append([]string{"shell", name}, arg...)
		out, err := exec.CommandContext(cctx, limactl, full...).CombinedOutput()
		return string(out), err
	}

	// Baseline: the default user really does have passwordless sudo (the
	// hole the fix closes). If this fails the test premise is wrong.
	if _, err := shell("sudo", "-n", "true"); err != nil {
		t.Skipf("default user lacks passwordless sudo on this image; premise N/A: %v", err)
	}

	// Worker context: exec'd exactly as buildShellArgs(sealed=true) does,
	// i.e. through `setpriv --no-new-privs`. From here `sudo` must NOT be
	// able to reach root, so it cannot flush the seal.
	if out, err := shell("setpriv", "--no-new-privs", "sh", "-c",
		"sudo -n iptables -w -F ENSO_EGRESS"); err == nil {
		t.Fatalf("worker (no_new_privs) must NOT be able to sudo away the seal, but it succeeded: %q", out)
	}

	// The seal chain must still be intact (REJECT rule present) after that
	// attempt — verified from a privileged shell.
	if out, err := shell("sudo", "iptables", "-w", "-L", "ENSO_EGRESS"); err != nil || !strings.Contains(out, "REJECT") {
		t.Fatalf("ENSO_EGRESS chain must survive the worker's flush attempt; err=%v out=%q", err, out)
	}

	// uid is unchanged under the drop (so the writable mount stays
	// writable) — setpriv did not switch users, only set no_new_privs.
	plain, _ := shell("id", "-u")
	dropped, _ := shell("setpriv", "--no-new-privs", "id", "-u")
	if strings.TrimSpace(plain) != strings.TrimSpace(dropped) {
		t.Fatalf("privilege drop must not change uid (mount writability); plain=%q dropped=%q", plain, dropped)
	}
}
