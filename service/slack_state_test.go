package service

import (
	"testing"
	"time"
)

func TestSlackState(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	state, err := newSlackState("secret", 1, 2, now)
	if err != nil {
		t.Fatal(err)
	}
	user, workspace, err := parseSlackState("secret", state, now.Add(SlackStateTTL))
	if err != nil || user != 1 || workspace != 2 {
		t.Fatalf("got %d, %d, %v", user, workspace, err)
	}

	if _, _, err := parseSlackState("secret", state, now.Add(SlackStateTTL+time.Second)); err == nil {
		t.Error("expired state accepted")
	}
	if _, _, err := parseSlackState("other", state, now); err == nil {
		t.Error("state signed with another secret accepted")
	}
	if _, _, err := parseSlackState("", "1.2.9999999999."+signSlackState("", "1.2.9999999999"), now); err == nil {
		t.Error("state accepted without a configured secret")
	}
	if _, err := newSlackState("", 1, 2, now); err == nil {
		t.Error("state issued without a configured secret")
	}
}
