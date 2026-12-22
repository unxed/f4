//go:build windows

package wpd

import (
	"context"
	"errors"
	"testing"
)

func TestWithCOMApartmentRunsCallback(t *testing.T) {
	called := false
	if err := withCOMApartment(context.Background(), "test WPD call", func() error {
		called = true
		return nil
	}); err != nil {
		t.Fatalf("withCOMApartment() error = %v", err)
	}
	if !called {
		t.Fatal("withCOMApartment() did not call callback")
	}
}

func TestWithCOMApartmentHonorsCancellationBeforeCOM(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	err := withCOMApartment(ctx, "test WPD call", func() error {
		called = true
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("withCOMApartment() error = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("withCOMApartment() called callback after cancellation")
	}
}

func TestWithCOMApartmentHonorsCancellationAfterCallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	called := false
	err := withCOMApartment(ctx, "test WPD call", func() error {
		called = true
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("withCOMApartment() error = %v, want context.Canceled", err)
	}
	if !called {
		t.Fatal("withCOMApartment() did not call callback")
	}
}

func TestWithCOMApartmentReturnsCallbackError(t *testing.T) {
	want := errors.New("WPD callback failed")
	err := withCOMApartment(context.Background(), "test WPD call", func() error {
		return want
	})
	if !errors.Is(err, want) {
		t.Fatalf("withCOMApartment() error = %v, want %v", err, want)
	}
}
