package settings

import (
	"context"
	"testing"

	"github.com/unxed/vtui"
)

func TestSettingsTaskContextSurvivesContextValues(t *testing.T) {
	want := &vtui.TaskContext{}
	ctx := context.WithValue(context.Background(), settingsTaskContextKey{}, want)

	got, ok := settingsTaskContext(ctx)
	if !ok || got != want {
		t.Fatalf("settingsTaskContext() = (%p, %v), want (%p, true)", got, ok, want)
	}
}

func TestSettingsTaskContextRejectsPlainContext(t *testing.T) {
	if got, ok := settingsTaskContext(context.Background()); ok || got != nil {
		t.Fatalf("settingsTaskContext() = (%p, %v), want (nil, false)", got, ok)
	}
}
