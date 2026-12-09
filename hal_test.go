package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestExecChassisPowerStatusContract(t *testing.T) {
	cfg, _ := testConfig(t)
	boot := newBootdevStore(cfg.BootdevPath)

	on := &execChassis{commands: commandLines{PowerStatus: "true"}, timeout: cfg.commandTimeout(), boot: boot}
	state, err := on.PowerState(context.Background())
	if err != nil || !state {
		t.Fatalf("exit 0: state=%t err=%v, want on", state, err)
	}

	off := &execChassis{commands: commandLines{PowerStatus: "false"}, timeout: cfg.commandTimeout(), boot: boot}
	state, err = off.PowerState(context.Background())
	if err != nil || state {
		t.Fatalf("exit 1: state=%t err=%v, want off", state, err)
	}

	bad := &execChassis{commands: commandLines{PowerStatus: "exit 2"}, timeout: cfg.commandTimeout(), boot: boot}
	if _, err = bad.PowerState(context.Background()); err == nil {
		t.Fatal("exit 2 accepted as a power state")
	}
}

// A command that leaves a background process holding stdout returns once
// the shell exits, not when the background process does.
func TestExecChassisReturnsWhenShellExits(t *testing.T) {
	cfg, _ := testConfig(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() { killPIDFile(t, pidFile) })
	c := &execChassis{
		commands: commandLines{PowerStatus: "false", PowerOn: "sleep 10 & echo $! > " + pidFile},
		timeout:  cfg.commandTimeout(),
		boot:     newBootdevStore(cfg.BootdevPath),
	}
	start := time.Now()
	if err := c.SetPower(context.Background(), true); err != nil {
		t.Fatalf("SetPower: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("SetPower returned after %v, want shortly after the shell exits", elapsed)
	}
}

func killPIDFile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("read pid file: %v", err)
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Errorf("parse pid file: %v", err)
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		p.Kill()
	}
}

func recordingChassis(t *testing.T) (*execChassis, func() []string) {
	t.Helper()
	cfg, _ := testConfig(t)
	boot := newBootdevStore(cfg.BootdevPath)
	rec := filepath.Join(t.TempDir(), "ops")
	c := &execChassis{
		commands: commandLines{
			// Not "true": waitPowerOff would poll until the command timeout.
			PowerStatus: "false",
			PowerOn:     "printf 'on\\n' >> " + rec,
			PowerOff:    "printf 'off\\n' >> " + rec,
		},
		timeout: cfg.commandTimeout(),
		boot:    boot,
	}
	ops := func() []string {
		data, err := os.ReadFile(rec)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.Fatalf("read record: %v", err)
		}
		return strings.Fields(string(data))
	}
	return c, ops
}

// Without power_cycle, PowerCycle powers off, waits for off, then powers on.
func TestExecChassisPowerCycleFallback(t *testing.T) {
	c, ops := recordingChassis(t)
	if err := c.PowerCycle(context.Background()); err != nil {
		t.Fatalf("PowerCycle: %v", err)
	}
	if got := ops(); len(got) != 2 || got[0] != "off" || got[1] != "on" {
		t.Fatalf("op sequence = %v, want [off on]", got)
	}
}

func TestExecChassisSetPowerSkipsCurrentState(t *testing.T) {
	for _, on := range []bool{true, false} {
		c, ops := recordingChassis(t)
		c.commands.PowerStatus = powerStatusReporting(on)
		if err := c.SetPower(context.Background(), on); err != nil {
			t.Fatalf("SetPower(%t) with power already %t: %v", on, on, err)
		}
		if got := ops(); len(got) != 0 {
			t.Fatalf("SetPower(%t) with power already %t ran %v, want nothing", on, on, got)
		}
	}
}

func TestExecChassisSetPowerRunsOnStateChange(t *testing.T) {
	for _, on := range []bool{true, false} {
		c, ops := recordingChassis(t)
		c.commands.PowerStatus = powerStatusReporting(!on)
		if err := c.SetPower(context.Background(), on); err != nil {
			t.Fatalf("SetPower(%t) with power %t: %v", on, !on, err)
		}
		want := "off"
		if on {
			want = "on"
		}
		if got := ops(); len(got) != 1 || got[0] != want {
			t.Fatalf("SetPower(%t) with power %t ran %v, want [%s]", on, !on, got, want)
		}
	}
}

func powerStatusReporting(on bool) string {
	if on {
		return "true"
	}
	return "false"
}

// Without reset, ColdReset falls back to a power cycle.
func TestExecChassisColdResetFallsBackToCycle(t *testing.T) {
	c, ops := recordingChassis(t)
	if err := c.ColdReset(context.Background()); err != nil {
		t.Fatalf("ColdReset: %v", err)
	}
	if got := ops(); len(got) != 2 || got[0] != "off" || got[1] != "on" {
		t.Fatalf("op sequence = %v, want [off on]", got)
	}
}

// A machine whose power on takes a moment: the state file appears only once
// the command has finished, so a second request arriving meanwhile still
// reads the machine as off.
func slowStartingChassis(t *testing.T) (*execChassis, func() []string) {
	t.Helper()
	c, ops := recordingChassis(t)
	state := filepath.Join(t.TempDir(), "power")
	c.commands.PowerStatus = "test -f " + state
	c.commands.PowerOn = c.commands.PowerOn + "; sleep 0.3; touch " + state
	return c, ops
}

func TestExecChassisPowerOnRequestedTwiceAtOnceRunsOnce(t *testing.T) {
	c, ops := slowStartingChassis(t)

	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { errs <- c.SetPower(context.Background(), true) }()
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("SetPower: %v", err)
		}
	}

	if got := ops(); len(got) != 1 || got[0] != "on" {
		t.Fatalf("op sequence = %v, want [on]", got)
	}
}
