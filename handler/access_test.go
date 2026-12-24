package handler

import (
	"core/domain"
	"core/models"
	"core/service"
	"core/ws"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/labstack/echo"
	"gorm.io/gorm"
)

// User 1 is a member of workspace 1. The embedded nil interfaces make any
// unexpected domain call panic.
type fakeMembers struct{ domain.ManageWorkspaceDomain }

func (fakeMembers) GetByWorkspaceIdAndUser(p models.ManageWorkspace) (models.ManageWorkspace, error) {
	if p.WorkspaceID == 1 && p.JoinedUserID == 1 {
		return models.ManageWorkspace{IsAccepted: true}, nil
	}
	return models.ManageWorkspace{}, gorm.ErrRecordNotFound
}

type fakeSlack struct {
	domain.SlackDomain
	saved []models.SlackInstallation
}

func (f *fakeSlack) ExchangeOAuthCode(string) (models.SlackOAuthResponse, error) {
	return models.SlackOAuthResponse{OK: true}, nil
}

func (f *fakeSlack) SaveInstallation(i models.SlackInstallation) error {
	f.saved = append(f.saved, i)
	return nil
}

func (f *fakeSlack) GetInstallationByWorkspaceID(int64) (models.SlackInstallation, error) {
	return models.SlackInstallation{}, nil
}

func call(t *testing.T, fn echo.HandlerFunc, target string, user int64, cookies ...*http.Cookie) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)
	c.Set("id", user)
	if err := fn(c); err != nil {
		t.Fatal(err)
	}
	return rec.Result()
}

func TestSlackLinking(t *testing.T) {
	t.Setenv("JWT_SECRET", "test-secret")
	slack := &fakeSlack{}
	h := &SlackHandler{SlackService: service.SlackService{SlackDomain: slack, ManageWorkspaceDomain: fakeMembers{}}}

	for name, fn := range map[string]echo.HandlerFunc{"install": h.Install, "status": h.Status} {
		if got := call(t, fn, "/?workspace_id=1", 2).StatusCode; got != http.StatusForbidden {
			t.Errorf("%s by outsider: status %d, want 403", name, got)
		}
	}

	resp := call(t, h.Install, "/?workspace_id=1", 1)
	if resp.StatusCode != http.StatusTemporaryRedirect || len(resp.Cookies()) != 1 {
		t.Fatalf("install by member: status %d, cookies %v", resp.StatusCode, resp.Cookies())
	}
	location, err := resp.Location()
	if err != nil {
		t.Fatal(err)
	}
	state, cookie := location.Query().Get("state"), resp.Cookies()[0]
	callback := func(state string, cookies ...*http.Cookie) int {
		return call(t, h.OAuthCallback, "/?code=x&state="+url.QueryEscape(state), 0, cookies...).StatusCode
	}
	withCookie := func(state string) (string, *http.Cookie) {
		return state, &http.Cookie{Name: slackStateCookie, Value: state}
	}

	if got := callback(state); got != http.StatusBadRequest {
		t.Errorf("another browser: status %d, want 400", got)
	}
	parts := strings.Split(state, ".")
	parts[1] = "2"
	for name, forged := range map[string]string{"bare workspace id": "1", "edited workspace": strings.Join(parts, ".")} {
		if got := callback(withCookie(forged)); got != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", name, got)
		}
	}
	if len(slack.saved) != 0 {
		t.Fatalf("rejected callbacks saved %v", slack.saved)
	}

	if got := callback(state, cookie); got != http.StatusTemporaryRedirect {
		t.Errorf("valid callback: status %d, want 307", got)
	}
	if len(slack.saved) != 1 || slack.saved[0].WorkspaceID != 1 {
		t.Errorf("saved %v, want one installation for workspace 1", slack.saved)
	}
}

type fakeDMs struct{ domain.DMDomain }

func (fakeDMs) GetConversationByID(id int64) (models.DMConversation, error) {
	if id == 7 {
		return models.DMConversation{ID: 7, Participant1ID: 1, Participant2ID: 2}, nil
	}
	return models.DMConversation{}, gorm.ErrRecordNotFound
}

func TestDMWebSocketAccess(t *testing.T) {
	hub := ws.NewHub()
	h := &DMHandler{DMService: service.DMService{DMDomain: fakeDMs{}}, Hub: hub}
	e := echo.New()
	e.GET("/ws", func(c echo.Context) error {
		id, _ := strconv.ParseInt(c.QueryParam("user"), 10, 64)
		c.Set("id", id)
		return h.ServeWS(c)
	})
	srv := httptest.NewServer(e)
	defer srv.Close()

	dial := func(user, conversation, origin string) (*websocket.Conn, int) {
		conn, resp, err := websocket.DefaultDialer.Dial(
			"ws"+strings.TrimPrefix(srv.URL, "http")+"/ws?user="+user+"&conversation_id="+conversation,
			http.Header{"Origin": {origin}})
		if resp == nil {
			t.Fatal(err)
		}
		return conn, resp.StatusCode
	}

	const frontend = "https://commitlens.tech"
	for name, a := range map[string][3]string{
		"outsider":             {"3", "7", frontend},
		"unknown conversation": {"1", "8", frontend},
		"another website":      {"1", "7", "https://evil.example"},
	} {
		if _, got := dial(a[0], a[1], a[2]); got != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", name, got)
		}
	}

	for _, origin := range []string{frontend, srv.URL} {
		conn, got := dial("2", "7", origin)
		if got != http.StatusSwitchingProtocols {
			t.Fatalf("participant from %s: status %d, want 101", origin, got)
		}
		defer conn.Close()
		received := make(chan error, 1)
		go func() {
			_, _, err := conn.ReadMessage()
			received <- err
		}()
		// Registration is asynchronous, so repeat until a message arrives.
		for deadline := time.After(2 * time.Second); ; {
			hub.Broadcast(7, "hello")
			select {
			case err := <-received:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Millisecond):
				continue
			case <-deadline:
				t.Fatal("participant received no message")
			}
			break
		}
	}
}
