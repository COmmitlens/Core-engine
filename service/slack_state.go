package service

import (
	"core/utils"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// SlackStateTTL is how long a user has to approve the Slack installation.
const SlackStateTTL = 10 * time.Minute

// The OAuth state records who started a Slack installation and for which
// workspace. It is signed because Slack returns it through the user's browser.
// Format: <userID>.<workspaceID>.<expiry>.<signature>

func signSlackState(secret, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	// The prefix keeps this signature from being valid for any other use of the secret.
	mac.Write([]byte("slack-oauth-state:" + payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func newSlackState(secret string, userID, workspaceID int64, now time.Time) (string, error) {
	if secret == "" {
		return "", fmt.Errorf("JWT_SECRET is not configured")
	}
	payload := fmt.Sprintf("%d.%d.%d", userID, workspaceID, now.Add(SlackStateTTL).Unix())
	return payload + "." + signSlackState(secret, payload), nil
}

func parseSlackState(secret, state string, now time.Time) (userID, workspaceID int64, err error) {
	i := strings.LastIndex(state, ".")
	if secret == "" || i < 0 {
		return 0, 0, utils.ErrAccessDenied
	}
	payload, signature := state[:i], state[i+1:]
	if !hmac.Equal([]byte(signSlackState(secret, payload)), []byte(signature)) {
		return 0, 0, utils.ErrAccessDenied
	}
	var expiry int64
	if _, err := fmt.Sscanf(payload, "%d.%d.%d", &userID, &workspaceID, &expiry); err != nil {
		return 0, 0, utils.ErrAccessDenied
	}
	if now.Unix() > expiry {
		return 0, 0, utils.ErrAccessDenied
	}
	return userID, workspaceID, nil
}
