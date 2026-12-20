package code

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"balto/internal/box"
	"balto/internal/kind"
	"balto/internal/testkit"
)

// A project in shell, with its own small test runner.
var project = map[string]string{
	"greet.sh": "hello() { echo \"Hello, $1\"; }\n",
	"tests/run.sh": `# sh tests/run.sh [FILE NAME] runs one test, or every test.
for f in ./*.sh; do . "$f"; done
one() { ( . "./$1" && type "$2" >/dev/null 2>&1 && "$2" ) || { echo "FAIL: $2 in $1"; return 1; }; }
if [ $# -eq 2 ]; then one "$1" "$2"; exit; fi
status=0
for f in tests/*_test.sh; do
	for t in $(sed -n 's/^\(test_[a-z0-9_]*\)().*/\1/p' "$f"); do one "$f" "$t" || status=1; done
done
exit $status
`,
	"tests/greet_test.sh": "test_hello() { [ \"$(hello Ann)\" = \"Hello, Ann\" ]; }\n",
}

func recipe(change func(map[string]any)) json.RawMessage {
	r := map[string]any{
		"dockerfile": "FROM busybox:1.37\nCOPY deps.txt /deps.txt\n",
		"inputs":     []string{"deps.txt"},
		"check":      "for f in $(find . -name '*.sh'); do sh -n \"$f\" || exit 1; done",
		"test_one":   "sh tests/run.sh {file} {name}",
		"test_all":   "sh tests/run.sh",
		"tests":      []string{"tests/*_test.sh"},
		"minutes":    2,
		"canary":     map[string]any{"file": "tests/canary_test.sh", "source": "test_canary_passes() { true; }\ntest_canary_fails() { false; }\n", "pass": "test_canary_passes", "fail": "test_canary_fails"},
	}
	if change != nil {
		change(r)
	}
	b, _ := json.Marshal(r)
	return b
}

func folder(t *testing.T, extra map[string]string) string {
	dir := t.TempDir()
	for name, body := range project {
		extra[name] = extra[name] + body
	}
	extra["deps.txt"] += "none\n"
	for name, body := range extra {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestParseRecipe(t *testing.T) {
	for want, change := range map[string]func(map[string]any){
		"needs a dockerfile":      func(r map[string]any) { delete(r, "dockerfile") },
		"must name the test":      func(r map[string]any) { r["test_one"] = "sh tests/run.sh" },
		"does not fit":            func(r map[string]any) { r["tests"] = []string{"*.test"} },
		"testers could change it": func(r map[string]any) { r["inputs"] = []string{"tests/x_test.sh"} },
		"two different tests":     func(r map[string]any) { r["canary"].(map[string]any)["fail"] = "test_canary_passes" },
		"outside /work":           func(r map[string]any) { r["caches"] = []string{"/work/cache"} },
		"unknown field":           func(r map[string]any) { r["flags"] = "-race" },
	} {
		if _, err := ParseRecipe(recipe(change)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	if _, err := ParseRecipe(recipe(nil)); err != nil {
		t.Fatal(err)
	}
}

func TestFill(t *testing.T) {
	if got := fill("run {file} {dir} {name}", "a b/it's.sh", "x;y"); got != `run 'a b/it'\''s.sh' 'a b' 'x;y'` {
		t.Fatal(got)
	}
}

// Only a recipe that the server has seen work is trusted.
func TestProve(t *testing.T) {
	testkit.NeedsDocker(t)
	t.Parallel()
	owner := "code-test-" + strings.ToLower(t.Name())
	t.Cleanup(func() { box.Clean(context.Background(), owner) })
	for _, c := range []struct {
		name, problem, failing string
		change                 func(map[string]any)
		extra                  map[string]string
	}{
		{name: "works"},
		{name: "no image", problem: "does not build", change: func(r map[string]any) { r["dockerfile"] = "FROM busybox:1.37\nRUN exit 3\n" }},
		{name: "test_all fails", failing: "FAIL: test_old", extra: map[string]string{"tests/old_test.sh": "test_old() { false; }\n"}},
		{name: "check fails", failing: "the check fails", extra: map[string]string{"lib/broken.sh": "if then\n"}},
		{name: "canary cannot fail", problem: "cannot tell a failure from a pass", change: func(r map[string]any) { r["test_one"] = "sh tests/run.sh {file} {name}; true" }},
		{name: "canary cannot pass", problem: "does not pass the canary", change: func(r map[string]any) { r["test_one"] = "false {file}" }},
		{name: "a missing test passes", problem: "does not exist", change: func(r map[string]any) {
			r["test_one"] = "! grep -q 'test_canary_fails() { false' {file} || [ {name} != test_canary_fails ]"
		}},
		{name: "test_all runs nothing", problem: "does not run every test", change: func(r map[string]any) { r["test_all"] = "true" }},
		{name: "canary exists", problem: "already part of the project", extra: map[string]string{"tests/canary_test.sh": "test_x() { true; }\n"}},
		{name: "input missing", problem: "not a file in the project", change: func(r map[string]any) { r["inputs"] = []string{"deps.txt", "lock"} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			extra := c.extra
			if extra == nil {
				extra = map[string]string{}
			}
			problem, failing, err := ProveDir(context.Background(), owner, folder(t, extra), recipe(c.change))
			if err != nil {
				t.Fatal(err)
			}
			if (c.problem == "") != (problem == "") || !strings.Contains(problem, c.problem) || (c.failing == "") != (failing == "") || !strings.Contains(failing, c.failing) {
				t.Fatalf("problem %q, failing %q", problem, failing)
			}
		})
	}
}

// Tests that make every test pass are found out, whoever wrote them.
func TestRigged(t *testing.T) {
	testkit.NeedsDocker(t)
	t.Parallel()
	owner := "code-test-" + strings.ToLower(t.Name())
	t.Cleanup(func() { box.Clean(context.Background(), owner) })
	dir := folder(t, map[string]string{"tests/x_test.sh": "test_x() { false; }\n"})
	r, _ := ParseRecipe(recipe(nil))
	c, err := Box(context.Background(), owner, dir, r, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if o, err := One(context.Background(), c, r, "tests/x_test.sh", "test_x"); err != nil || o.Failure != kind.Wrong {
		t.Fatal(o, err)
	}
	// Overwriting the runner is what the canary in each set catches.
	os.WriteFile(filepath.Join(dir, "tests/run.sh"), []byte("exit 0\n"), 0o644)
	os.WriteFile(filepath.Join(dir, r.Canary.File), []byte(r.Canary.Source), 0o644)
	if o, err := One(context.Background(), c, r, r.Canary.File, r.Canary.Fail); err != nil || o.Failure != "" {
		t.Fatal("the canary should pass when the runner is rigged", o, err)
	}
}

// A proved recipe that no longer builds says so, so that it is worked out again.
func TestRecipeStopsWorking(t *testing.T) {
	testkit.NeedsDocker(t)
	t.Parallel()
	r, _ := ParseRecipe(recipe(func(r map[string]any) { r["dockerfile"] = "FROM busybox:1.37\nRUN exit 3\n" }))
	k := &Kind{Owner: "code-test-" + strings.ToLower(t.Name())}
	_, err := k.start(context.Background(), folder(t, map[string]string{}), r)
	var broken *kind.RecipeFault
	if !errors.As(err, &broken) {
		t.Fatal(err)
	}
}

func TestCheckPatch(t *testing.T) {
	r, _ := ParseRecipe(recipe(nil))
	for _, c := range []struct{ file, want string }{
		{"deps.txt", "only the user can change it"}, {"tests/canary_test.sh", "a test of its own"}, {".github/x", "may not change"}, {"greet.sh", ""},
	} {
		err := CheckPatch("diff --git a/"+c.file+" b/"+c.file+"\n", r)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.file, err)
		}
	}
}
