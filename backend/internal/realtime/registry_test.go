package realtime

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRegistryResumeUnblocksBeginDrain(t *testing.T) {
	reg := NewRegistry("rt-resume-test", nil, nil)
	defer reg.Close()

	rm := NewRoom(RoomConfig{
		RoomID:       "rm-active-resume",
		MatchID:      "mt-active-resume",
		GameID:       "sky-island",
		InstanceID:   reg.InstanceID(),
		Seed:         42,
		MaxTicks:     1000,
		TickInterval: 20 * time.Millisecond,
		Players:      []string{"p1"},
		OnClosed: func(id string) {
			reg.UnregisterRoom(id)
		},
	})
	if err := reg.RegisterRoom(rm); err != nil {
		t.Fatalf("register room: %v", err)
	}
	defer rm.Stop()

	drainErrCh := make(chan error, 1)
	go func() {
		drainErrCh <- reg.BeginDrain(context.Background())
	}()

	deadline := time.Now().Add(time.Second)
	for reg.State() != StateDraining && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if reg.State() != StateDraining {
		t.Fatalf("expected StateDraining, got %s", reg.State())
	}

	resumeDone := make(chan struct{})
	go func() {
		reg.Resume()
		close(resumeDone)
	}()

	select {
	case <-resumeDone:
	case <-time.After(time.Second):
		t.Fatal("Resume blocked waiting for BeginDrain(context.Background())")
	}

	select {
	case err := <-drainErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from aborted BeginDrain, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("BeginDrain did not exit after Resume")
	}

	if reg.State() != StateRunning {
		t.Fatalf("expected StateRunning after Resume, got %s", reg.State())
	}
	if _, ok := reg.GetRoom("rm-active-resume"); !ok {
		t.Fatal("expected active room to remain running after Resume")
	}
}
