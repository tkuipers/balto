package toy

import "testing"

func TestRun(t *testing.T) {
	s := Solution{Table: map[string]string{"1": "2", "c": "crash", "s": "slow", "f": "flaky:9"}}
	for _, c := range []struct {
		in, want string
		repeat   int
		failure  string
	}{
		{"1", "2", 0, ""}, {"1", "3", 0, Wrong}, {"none", "3", 0, Wrong},
		{"c", "1", 0, Crash}, {"s", "1", 0, Slow},
		{"f", "9", 0, ""}, {"f", "9", 1, Crash},
		{"1", Random, 0, ""}, {"1", Random, 1, Wrong},
	} {
		if f, _ := Run(s, Test{c.in, c.want}, c.repeat); f != c.failure {
			t.Errorf("%s=%s repeat %d: %q", c.in, c.want, c.repeat, f)
		}
	}
	if s.Steady() || !Empty.Steady() {
		t.Error("steady")
	}
}
