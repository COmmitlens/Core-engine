package handler

import (
	"core/config"
	"core/models"
	"core/service"
	"core/utils"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo"
)

type SlackHandler struct {
	SlackService service.SlackService
}

// POST /v1/slack/events
// Receives all events from Slack (message events, url_verification challenge).
func (h *SlackHandler) HandleEvent(c echo.Context) error {
	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return c.JSON(http.StatusBadRequest, nil)
	}

	// Verify the request genuinely came from Slack
	signingSecret := config.GetConfig().SlackSigningSecret
	if signingSecret == "" {
		log.Println("[slack] rejecting event: SLACK_APP_SIGNING_SECRET is not configured")
	}
	if !verifySlackSignature(c.Request().Header, body, signingSecret, time.Now()) {
		return c.JSON(http.StatusUnauthorized, nil)
	}

	var payload models.SlackEventPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return c.JSON(http.StatusBadRequest, nil)
	}

	// One-time URL verification challenge from Slack
	if payload.Type == "url_verification" {
		return c.JSON(http.StatusOK, map[string]string{
			"challenge": payload.Challenge,
		})
	}

	// Handle callback events
	if payload.Type == "event_callback" {
		event := payload.Event

		// Ignore messages sent by bots (including our own) to prevent loops
		if event.BotID != "" || event.Type != "message" || event.SubType != "" {
			return c.JSON(http.StatusOK, nil)
		}

		// Hand off to service — non-blocking, respond to Slack within 3s
		go h.SlackService.HandleMessage(models.SlackMessageEvent{
			TeamID:    payload.TeamID,
			ChannelID: event.Channel,
			UserID:    event.User,
			Text:      event.Text,
			Timestamp: event.Ts,
			ThreadTS:  event.ThreadTs,
			Slack:     true,
		})
	}

	return c.JSON(http.StatusOK, nil)
}

// slackStateCookie ties the OAuth callback to the browser that started it.
const slackStateCookie = "slack_oauth_state"

func slackError(c echo.Context, err error) error {
	status := http.StatusInternalServerError
	if errors.Is(err, utils.ErrAccessDenied) {
		status = http.StatusForbidden
	}
	return c.JSON(status, map[string]string{"error": err.Error()})
}

// GET /v1/slack/install?workspace_id=123
// Redirects the user to Slack's OAuth authorization page. The signed OAuth `state`
// tells the callback which CommitLens workspace to link the Slack team to.
func (h *SlackHandler) Install(c echo.Context) error {
	workspaceID, err := strconv.ParseInt(c.QueryParam("workspace_id"), 10, 64)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "a valid workspace_id is required"})
	}
	state, err := h.SlackService.StartOAuth(c.Get("id").(int64), workspaceID)
	if err != nil {
		return slackError(c, err)
	}
	c.SetCookie(&http.Cookie{
		Name:     slackStateCookie,
		Value:    state,
		HttpOnly: true,
		Secure:   true,
		Path:     "/",
		MaxAge:   int(service.SlackStateTTL.Seconds()),
		SameSite: http.SameSiteLaxMode,
	})

	cfg := config.GetConfig()
	scopes := "channels:history,channels:read,chat:write,users:read,groups:history"
	redirectURL := fmt.Sprintf(
		"https://slack.com/oauth/v2/authorize?client_id=%s&scope=%s&redirect_uri=%s&state=%s",
		cfg.SlackClientID, scopes, cfg.SlackRedirectURI, state,
	)
	return c.Redirect(http.StatusTemporaryRedirect, redirectURL)
}

// GET /v1/slack/oauth/callback?code=xxx&state=xxx
// Slack redirects here after the user approves the app installation.
// `state` is the signed value we set in Install.
func (h *SlackHandler) OAuthCallback(c echo.Context) error {
	code := c.QueryParam("code")
	if code == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "missing code"})
	}
	state := c.QueryParam("state")
	cookie, err := c.Cookie(slackStateCookie)
	if err != nil || state == "" || cookie.Value != state {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid or expired state, please connect Slack again"})
	}
	c.SetCookie(&http.Cookie{Name: slackStateCookie, Value: "", MaxAge: -1, Path: "/"})

	if err := h.SlackService.CompleteOAuth(code, state); err != nil {
		return slackError(c, err)
	}

	cfg := config.GetConfig()
	return c.Redirect(http.StatusTemporaryRedirect, cfg.FrontendUrl+"/slack/connected")
}

// GET /v1/slack/status?workspace_id=123
// Returns whether a CommitLens workspace has a connected Slack installation.
func (h *SlackHandler) Status(c echo.Context) error {
	workspaceIDStr := c.QueryParam("workspace_id")
	if workspaceIDStr == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "workspace_id is required"})
	}
	workspaceID, err := strconv.ParseInt(workspaceIDStr, 10, 64)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid workspace_id"})
	}

	install, err := h.SlackService.GetStatusByWorkspace(c.Get("id").(int64), workspaceID)
	if errors.Is(err, utils.ErrAccessDenied) {
		return slackError(c, err)
	}
	if err != nil {
		// Not connected — return connected:false, not an error
		return c.JSON(http.StatusOK, map[string]interface{}{"connected": false})
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"connected":       true,
		"slack_team_name": install.SlackTeamName,
		"slack_team_id":   install.SlackTeamID,
	})
}

// slackMaxClockSkew bounds how far a request timestamp may be from now, which
// limits replay of captured requests.
const slackMaxClockSkew = 5 * time.Minute

// verifySlackSignature validates that the request was signed by Slack.
// It fails closed: a missing secret or malformed timestamp rejects the request.
func verifySlackSignature(headers http.Header, body []byte, signingSecret string, now time.Time) bool {
	if signingSecret == "" {
		return false
	}

	timestamp := headers.Get("X-Slack-Request-Timestamp")
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	skew := now.Sub(time.Unix(ts, 0))
	if skew > slackMaxClockSkew || skew < -slackMaxClockSkew {
		return false
	}

	mac := hmac.New(sha256.New, []byte(signingSecret))
	fmt.Fprintf(mac, "v0:%s:", timestamp)
	mac.Write(body)
	expected := "v0=" + hex.EncodeToString(mac.Sum(nil))

	return hmac.Equal([]byte(expected), []byte(headers.Get("X-Slack-Signature")))
}
