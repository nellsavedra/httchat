package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/nellsavedra/httchat/internal/api"
)

func TestNewOnlyAcceptsSafeServers(t *testing.T) {
	for server, want := range map[string]string{ // "" if it is not valid
		"http://127.0.0.1:8080":         "http://127.0.0.1:8080",
		"http://localhost:8080/":        "http://localhost:8080",
		"http://[::1]:8080":             "http://[::1]:8080",
		"https://chat.example.com":      "https://chat.example.com",
		" Chat.Example.com/ ":           "https://chat.example.com",
		"chat.example.com:8080":         "https://chat.example.com:8080",
		"127.0.0.1:8080":                "http://127.0.0.1:8080",
		"localhost:8080":                "http://localhost:8080",
		"192.168.1.5:8080":              "https://192.168.1.5:8080",
		"http://chat.example.com":       "",
		"http://192.168.1.5:8080":       "",
		"http://localhost.example.com":  "",
		"http://127.0.0.1@example.com":  "",
		"https://me:pass@example.com":   "",
		"ana@example.com":               "",
		"ftp://127.0.0.1":               "",
		"":                              "",
		"https://":                      "",
		"https://chat.example.com/?a=b": "",
	} {
		got := ""
		c, err := New(server)
		if err == nil {
			got = c.Server()
		}
		if got != want {
			t.Errorf("New(%q) = %q, %v; want %q", server, got, err, want)
		}
	}
}

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	c, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c.minRetry, c.maxRetry = time.Millisecond, 5*time.Millisecond
	c.SetToken("secret")
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return c
}

func TestDoesNotFollowRedirects(t *testing.T) {
	var stolen atomic.Bool
	thief := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { stolen.Store(true) }))
	defer thief.Close()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, thief.URL, http.StatusTemporaryRedirect)
	})
	if _, err := c.Send(t.Context(), "general", "hello"); err == nil {
		t.Error("a redirect should be an error")
	}
	if stolen.Load() {
		t.Error("the request followed the redirect")
	}
}

func TestCheckTellsWhetherTheServerIsCompatible(t *testing.T) {
	for name, test := range map[string]struct {
		status       int
		body         string
		incompatible bool
		want         string // in the error; empty if there is none
	}{
		"this version":      {200, fmt.Sprintf(`{"name":"httchat","api":%d,"more":true}`, api.Version), false, ""},
		"newer":             {200, fmt.Sprintf(`{"name":"httchat","api":%d}`, api.Version+1), true, "needs a newer version"},
		"older":             {200, `{"name":"httchat"}`, true, "older version"},
		"a web page":        {200, "<!doctype html>", true, "there is no httchat server"},
		"another API":       {200, `{"name":"other","api":1}`, true, "there is no httchat server"},
		"something else":    {200, `[1]`, true, "there is no httchat server"},
		"not found":         {404, "not found", true, "there is no httchat server"},
		"with its own door": {302, "", true, "there is no httchat server"},
		"down for a moment": {502, "bad gateway", false, "502"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v1/server" {
					t.Errorf("it asks for %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(test.status)
				fmt.Fprint(w, test.body)
			})
			err := c.Check(t.Context())
			var incompatible *Incompatible
			if errors.As(err, &incompatible) != test.incompatible || (err == nil) != (test.want == "") {
				t.Fatalf("error: %v", err)
			}
			if err != nil && !strings.Contains(err.Error(), test.want) {
				t.Errorf("error: %v", err)
			}
		})
	}
	c, err := New("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	var incompatible *Incompatible
	if err := c.Check(t.Context()); err == nil || errors.As(err, &incompatible) {
		t.Errorf("nothing answers: %v", err)
	}
}

func TestEachProfileHasItsServer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir) // macOS and, with the next one, Linux
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("AppData", dir)
	store := func(profile string) ServerStore {
		s, err := NewServerStore(profile)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, server := range []string{"https://a.com", "https://b.com"} {
		if err := store("one").Save(server); err != nil {
			t.Fatal(err)
		}
		if got, err := store("one").Load(); got != server || err != nil {
			t.Errorf("Load = %q, %v", got, err)
		}
	}
	if got, err := store("two").Load(); got != "" || err != nil {
		t.Errorf("another profile: %q, %v", got, err)
	}
}

func sse(w http.ResponseWriter, format string, args ...any) {
	fmt.Fprintf(w, format, args...)
	w.(http.Flusher).Flush()
}

func TestFollowResumesWhereItWas(t *testing.T) {
	var queries []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("the token is missing")
		}
		queries = append(queries, "?"+r.URL.RawQuery)
		switch len(queries) {
		case 1:
			sse(w, ": connected\n\n") // and it drops before saying where it starts
		case 2:
			sse(w, "event: channels\nid: 5\ndata: [{\"name\":\"general\",\"member\":true}]\n\n")
			sse(w, "id: 6\nevent: message\ndata: {\"id\":6,\"text\":\"six\"}\n\n")
			// An event from a future version, a repeated message and an event without id.
			sse(w, "event: other\ndata: {\"id\":99}\n\nid: 6\nevent: message\ndata: {\"id\":6}\n\n")
			sse(w, "event: private\ndata: {\"from\":\"ana\",\"kind\":\"open\"}\n\n")
			sse(w, "event: requests\ndata: [{\"email\":\"eva@example.com\"}]\n\n")
		case 3:
			http.Error(w, "down", http.StatusBadGateway)
		case 4:
			// The list does not skip the messages that come after it.
			sse(w, "event: channels\nid: 6\ndata: []\n\n")
		case 5:
			sse(w, "id: 7\nevent: message\ndata: {\"id\":7,\"text\":\"seven\"}\n\n")
		default:
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, `{"error":%q,"message":"closed"}`, api.ErrUnauthorized)
		}
	})
	var got []string
	c.Follow(t.Context(), func(e Event) {
		switch e := e.(type) {
		case Channels:
			got = append(got, fmt.Sprint("channels:", len(e)))
		case NewMessage:
			got = append(got, e.Text)
		case Private:
			got = append(got, e.From+":"+e.Kind)
		case Requests:
			got = append(got, e[0].Email)
		case SessionClosed:
			got = append(got, "closed")
		}
	})
	if s := strings.Join(got, " "); s != "channels:1 six ana:open eva@example.com channels:0 seven closed" {
		t.Errorf("events: %s", s)
	}
	if s := strings.Join(queries, " "); s != "? ? ?after=6 ?after=6 ?after=6 ?after=7" {
		t.Errorf("queries: %s", s)
	}
}

func TestFollowReconnectsWhenNothingArrives(t *testing.T) {
	var conns atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		conns.Add(1)
		sse(w, ": connected\n\n")
		<-r.Context().Done() // a dead connection: open and silent
	})
	c.idleTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c.Follow(ctx, func(Event) {
		if conns.Load() >= 2 {
			cancel()
		}
	})
	if conns.Load() < 2 {
		t.Error("it did not reconnect")
	}
}

func TestTokensArePerServerAndProfile(t *testing.T) {
	keyring.MockInit()
	a := NewTokenStore("https://a.com", "one")
	if err := a.Save("token"); err != nil {
		t.Fatal(err)
	}
	for _, other := range []TokenStore{NewTokenStore("https://b.com", "one"), NewTokenStore("https://a.com", "two")} {
		if got, err := other.Load(); got != "" || err != nil {
			t.Errorf("%+v sees another store's token: %q, %v", other, got, err)
		}
	}
	if got, _ := a.Load(); got != "token" {
		t.Errorf("Load = %q", got)
	}
	if err := a.Delete(); err != nil {
		t.Fatal(err)
	}
	if err := a.Delete(); err != nil {
		t.Errorf("deleting twice: %v", err)
	}
}
