package cicheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestNoStepConditionHashesFiles keeps hashFiles out of step conditions.
// hashFiles walks the whole workspace, whatever its pattern, and GitHub gives
// an expression 120 seconds. A condition is evaluated when its step comes up,
// after whatever the steps before it left in the workspace: on a macOS runner,
// after the tests, the Codecov step's hashFiles('cover.out') ran out of time,
// and the template error turned a test job red after every test in it had
// passed. A
// shell step that tests for the file and sets an output does not walk
// anything.
func TestNoStepConditionHashesFiles(t *testing.T) {
	root := filepath.Join("..", "..")
	workflows, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	actions, err := filepath.Glob(filepath.Join(root, ".github", "actions", "*", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}

	conditions := 0
	for _, path := range append(workflows, actions...) {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.ToSlash(rel)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var file ciFile
		if err := yaml.Unmarshal(data, &file); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, step := range fileSteps(name, file) {
			if step.If == "" {
				continue
			}
			conditions++
			if strings.Contains(step.If, "hashFiles(") {
				t.Errorf("%s: the condition %q calls hashFiles, which walks the whole workspace; test for the file in a shell step instead", step.where, step.If)
			}
		}
	}
	// A parse that silently stopped seeing conditions would pass the loop.
	if conditions == 0 {
		t.Fatal("no step condition found under .github; the workflows were not read")
	}
}
