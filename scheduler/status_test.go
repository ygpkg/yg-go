package scheduler

import (
	"errors"
	"testing"
)

// TestRunStatusWhitelist 钉住状态白名单的字面值（DDL 无 CHECK，状态机是唯一来源）。
func TestRunStatusWhitelist(t *testing.T) {
	got := AllStatuses()
	want := []RunStatus{StatusRunning, StatusSucceeded, StatusFailed}
	if len(got) != len(want) {
		t.Fatalf("AllStatuses() = %v, want %v", got, want)
	}
	wantLiterals := []string{"running", "succeeded", "failed"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("AllStatuses()[%d] = %q, want %q", i, got[i], want[i])
		}
		if string(got[i]) != wantLiterals[i] {
			t.Errorf("status literal = %q, want %q", string(got[i]), wantLiterals[i])
		}
	}
	// AllStatuses 返回副本，修改它不影响白名单。
	got[0] = "mutated"
	if AllStatuses()[0] != StatusRunning {
		t.Fatal("AllStatuses returned shared backing array")
	}
}

// TestRunStatusValid 穷举白名单与非法值（大小写、空串、旧状态名等）。
func TestRunStatusValid(t *testing.T) {
	valid := map[RunStatus]bool{
		StatusRunning:   true,
		StatusSucceeded: true,
		StatusFailed:    true,
		"":              false,
		"pending":       false,
		"queued":        false,
		"done":          false,
		"RUNNING":       false,
		"succeeded ":    false,
		"success":       false,
		"error":         false,
	}
	for s, want := range valid {
		if got := s.Valid(); got != want {
			t.Errorf("RunStatus(%q).Valid() = %v, want %v", s, got, want)
		}
	}
}

// TestRunStatusTerminal 穷举终态判定。
func TestRunStatusTerminal(t *testing.T) {
	cases := []struct {
		s    RunStatus
		want bool
	}{
		{StatusRunning, false},
		{StatusSucceeded, true},
		{StatusFailed, true},
		{"", false},
		{"unknown", false},
	}
	for _, c := range cases {
		if got := c.s.Terminal(); got != c.want {
			t.Errorf("RunStatus(%q).Terminal() = %v, want %v", c.s, got, c.want)
		}
	}
}

// TestRunStatusTransitionsExhaustive 穷举 3x3 白名单矩阵 + 非法端点：
// 仅 running→succeeded、running→failed 合法；running→running、终态出发、未知状态全部非法。
func TestRunStatusTransitionsExhaustive(t *testing.T) {
	statuses := []RunStatus{StatusRunning, StatusSucceeded, StatusFailed, "", "pending", "RUNNING"}
	for _, from := range statuses {
		for _, to := range statuses {
			want := from == StatusRunning && (to == StatusSucceeded || to == StatusFailed)

			if got := from.CanTransitTo(to); got != want {
				t.Errorf("CanTransitTo(%q -> %q) = %v, want %v", from, to, got, want)
			}

			err := ValidateTransition(from, to)
			switch {
			case want:
				if err != nil {
					t.Errorf("ValidateTransition(%q -> %q) = %v, want nil", from, to, err)
				}
			case !from.Valid() || !to.Valid():
				if !errors.Is(err, ErrInvalidStatus) {
					t.Errorf("ValidateTransition(%q -> %q) = %v, want ErrInvalidStatus", from, to, err)
				}
			default:
				if !errors.Is(err, ErrInvalidTransition) {
					t.Errorf("ValidateTransition(%q -> %q) = %v, want ErrInvalidTransition", from, to, err)
				}
			}
		}
	}

	// 重点点名设计里明确要求不可覆盖/不可重复认领的迁移。
	for _, c := range [][2]RunStatus{
		{StatusSucceeded, StatusFailed},
		{StatusFailed, StatusSucceeded},
		{StatusSucceeded, StatusSucceeded},
		{StatusFailed, StatusFailed},
		{StatusSucceeded, StatusRunning},
		{StatusFailed, StatusRunning},
		{StatusRunning, StatusRunning},
	} {
		if err := ValidateTransition(c[0], c[1]); !errors.Is(err, ErrInvalidTransition) {
			t.Errorf("ValidateTransition(%q -> %q) = %v, want ErrInvalidTransition", c[0], c[1], err)
		}
	}
}
