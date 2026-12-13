// Package client talks to the httchat server and keeps the session in the system
// keychain.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nellsavedra/httchat/internal/api"
)

const (
	requestTimeout = 10 * time.Second
	// The server sends a heartbeat every 15 s: three missed ones mean a dead connection.
	defaultIdleTimeout = 45 * time.Second
	defaultMinRetry    = time.Second
	defaultMaxRetry    = 30 * time.Second
	maxEventLine       = 1 << 20
)

// Client is a connection to a server. It is safe for concurrent use.
type Client struct {
	base  string
	http  *http.Client
	token atomic.Pointer[string]

	idleTimeout, minRetry, maxRetry time.Duration
}

// New checks the server address. It only accepts http:// to this same machine: over
// the network, the token would travel unencrypted. Without http:// or https://, it
// picks the one that fits.
func New(server string) (*Client, error) {
	address := strings.TrimSpace(server)
	guess := !strings.Contains(address, "://")
	if guess {
		address = "https://" + address
	}
	u, err := url.Parse(strings.TrimRight(address, "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid server address: %q", server)
	}
	u.Host = strings.ToLower(u.Host) // the same server always has the same saved session
	ip := net.ParseIP(u.Hostname())
	local := u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()
	if guess && local {
		u.Scheme = "http"
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !local {
			return nil, errors.New("http:// only works for a server on this machine; use https:// for any other")
		}
	default:
		return nil, fmt.Errorf("the server address must start with https:// or http://: %q", server)
	}
	return &Client{
		base: u.String(),
		// No Timeout, which would cut the stream: each request sets its own.
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			// A redirect could take the token somewhere else.
			return http.ErrUseLastResponse
		}},
		idleTimeout: defaultIdleTimeout,
		minRetry:    defaultMinRetry,
		maxRetry:    defaultMaxRetry,
	}, nil
}

// Server is the normalized server address.
func (c *Client) Server() string { return c.base }

func (c *Client) SetToken(token string) { c.token.Store(&token) }

// Error is an error response from the server.
type Error struct {
	Status int
	Code   string
	// Message comes from the server: clean it before displaying it.
	Message string
}

func (e *Error) Error() string { return e.Message }

// HasCode reports whether err is a server response with that code.
func HasCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// Incompatible means that something answers at that address, but this client cannot
// use it.
type Incompatible struct{ reason string }

func (e *Incompatible) Error() string { return e.reason }

// Check makes sure that there is an httchat server that this client understands.
func (c *Client) Check(ctx context.Context) error {
	var info api.ServerInfo
	err := c.call(ctx, "GET", "/v1/server", nil, &info)
	var refused *Error
	switch {
	case errors.As(err, &refused) && refused.Status < 500, errors.Is(err, errUnreadable), err == nil && info.Name != api.ServerName:
		return &Incompatible{"there is no httchat server at " + c.base}
	case err != nil:
		return err // it may be down for a moment
	case info.API > api.Version:
		return &Incompatible{c.base + " needs a newer version of httchat than this one"}
	case info.API < api.Version:
		return &Incompatible{c.base + " runs an older version of httchat, which this one does not understand"}
	}
	return nil
}

func (c *Client) RequestCode(ctx context.Context, email string) error {
	return c.call(ctx, "POST", "/v1/auth/code", api.CodeRequest{Email: email}, nil)
}

// Login exchanges the code for a token, which is used from then on.
func (c *Client) Login(ctx context.Context, email, code, device string) (api.LoginResponse, error) {
	var res api.LoginResponse
	err := c.call(ctx, "POST", "/v1/auth/session", api.LoginRequest{Email: email, Code: code, Device: device}, &res)
	if err == nil {
		c.SetToken(res.Token)
	}
	return res, err
}

func (c *Client) Me(ctx context.Context) (api.User, error) {
	var u api.User
	return u, c.call(ctx, "GET", "/v1/me", nil, &u)
}

func (c *Client) SetAlias(ctx context.Context, alias string) (api.User, error) {
	var u api.User
	return u, c.call(ctx, "PUT", "/v1/me/alias", api.AliasRequest{Alias: alias}, &u)
}

func (c *Client) Sessions(ctx context.Context) ([]api.Session, error) {
	var list []api.Session
	return list, c.call(ctx, "GET", "/v1/sessions", nil, &list)
}

func (c *Client) CloseSession(ctx context.Context, id int64) error {
	return c.call(ctx, "DELETE", fmt.Sprintf("/v1/sessions/%d", id), nil, nil)
}

// Admit gives someone access to the server, or takes it away. Only for the admin.
func (c *Client) Admit(ctx context.Context, email string, accept bool) error {
	return c.call(ctx, "POST", "/v1/admissions", api.Admission{Email: email, Accept: accept}, nil)
}

// Block takes away the access of someone who already has an alias, or gives it back.
// Only for the admin.
func (c *Client) Block(ctx context.Context, alias string, blocked bool) error {
	return c.call(ctx, "POST", "/v1/admissions", api.Admission{Alias: alias, Accept: !blocked}, nil)
}

func (c *Client) Logout(ctx context.Context) error {
	return c.call(ctx, "POST", "/v1/auth/logout", nil, nil)
}

func channelPath(channel, rest string) string {
	return "/v1/channels/" + url.PathEscape(channel) + rest
}

// Channels returns the channels the user can join and those they are already in.
func (c *Client) Channels(ctx context.Context) ([]api.Channel, error) {
	var list []api.Channel
	return list, c.call(ctx, "GET", "/v1/channels", nil, &list)
}

func (c *Client) CreateChannel(ctx context.Context, name string, private bool) error {
	return c.call(ctx, "POST", "/v1/channels", api.ChannelRequest{Name: name, Private: private}, nil)
}

func (c *Client) JoinChannel(ctx context.Context, channel string) error {
	return c.call(ctx, "POST", channelPath(channel, "/join"), nil, nil)
}

func (c *Client) LeaveChannel(ctx context.Context, channel string) error {
	return c.call(ctx, "POST", channelPath(channel, "/leave"), nil, nil)
}

func (c *Client) Members(ctx context.Context, channel string) ([]api.Member, error) {
	var list []api.Member
	return list, c.call(ctx, "GET", channelPath(channel, "/members"), nil, &list)
}

func (c *Client) AddMember(ctx context.Context, channel, alias string) error {
	return c.call(ctx, "PUT", channelPath(channel, "/members/"+url.PathEscape(alias)), nil, nil)
}

func (c *Client) RemoveMember(ctx context.Context, channel, alias string) error {
	return c.call(ctx, "DELETE", channelPath(channel, "/members/"+url.PathEscape(alias)), nil, nil)
}

// Ban keeps someone out of a channel until Unban, or until its owner adds them.
func (c *Client) Ban(ctx context.Context, channel, alias string) error {
	return c.call(ctx, "PUT", channelPath(channel, "/bans/"+url.PathEscape(alias)), nil, nil)
}

func (c *Client) Unban(ctx context.Context, channel, alias string) error {
	return c.call(ctx, "DELETE", channelPath(channel, "/bans/"+url.PathEscape(alias)), nil, nil)
}

// MarkRead tells the user's other devices, and the next run, how far they have read.
func (c *Client) MarkRead(ctx context.Context, channel string, id int64) error {
	return c.call(ctx, "POST", channelPath(channel, "/read"), api.ReadRequest{ID: id}, nil)
}

// History returns the latest messages, oldest first.
func (c *Client) History(ctx context.Context, channel string, limit int) ([]api.Message, error) {
	var list []api.Message
	return list, c.call(ctx, "GET", channelPath(channel, "/messages?limit="+strconv.Itoa(limit)), nil, &list)
}

// Send returns the id of the new message, which also arrives through Follow.
func (c *Client) Send(ctx context.Context, channel, text string) (int64, error) {
	var res api.MessageResponse
	return res.ID, c.call(ctx, "POST", channelPath(channel, "/messages"), api.MessageRequest{Text: text}, &res)
}

// Delete deletes a message. Everyone finds out through a new one; see api.Message.
func (c *Client) Delete(ctx context.Context, channel string, id int64) error {
	return c.call(ctx, "DELETE", channelPath(channel, "/messages/"+strconv.FormatInt(id, 10)), nil, nil)
}

// SendPrivate hands a step of a private conversation to the clients that the other
// person has open right now.
func (c *Client) SendPrivate(ctx context.Context, alias string, step api.PrivateRequest) error {
	return c.call(ctx, "POST", "/v1/private/"+url.PathEscape(alias), step, nil)
}

func (c *Client) request(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if t := c.token.Load(); t != nil && *t != "" {
		req.Header.Set("Authorization", "Bearer "+*t)
	}
	return req, nil
}

func (c *Client) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := c.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return networkError(err)
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return responseError(res)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		return fmt.Errorf("%w: %w", errUnreadable, err)
	}
	return nil
}

var errUnreadable = errors.New("cannot understand the server response")

// networkError drops the URL that net/http adds, which is just noise. The context
// is also canceled when the stream has gone too long without receiving anything.
func networkError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return errors.New("the server is not responding")
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return errors.New("cannot connect to the server; it may be down")
	}
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	return fmt.Errorf("cannot connect to the server: %w", err)
}

func responseError(res *http.Response) error {
	var body api.Error
	err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&body)
	if err != nil || body.Message == "" {
		return &Error{Status: res.StatusCode, Message: "unexpected server response: " + res.Status}
	}
	return &Error{Status: res.StatusCode, Code: body.Code, Message: body.Message}
}

// Event is what Follow reports: one of the types below.
type Event any

type (
	// Disconnected arrives when the stream drops; Follow tries again after Retry.
	Disconnected struct {
		Err   error
		Retry time.Duration
	}
	// Channels are the channels the user is in. It is the first event of each
	// connection, and arrives again whenever the list changes.
	Channels []api.Channel
	// NewMessage is a new message, in order and never repeated.
	NewMessage struct{ api.Message }
	// Requests are the people waiting to be let in, for the admin. It arrives
	// whenever the list changes, and after connecting unless it is empty.
	Requests []api.AdmissionRequest
	// Private is a step of a private conversation. Some may get lost.
	Private struct{ api.PrivateEvent }
	// SessionClosed is the last event: the user has to log in again.
	SessionClosed struct{}
)

// Follow receives everything new from now on, and reconnects when the stream
// drops, resuming where it was. It ends when ctx is canceled or when the server no
// longer accepts the session.
func (c *Client) Follow(ctx context.Context, emit func(Event)) {
	retry := c.minRetry
	var last cursor
	for {
		connected, err := c.stream(ctx, &last, emit)
		if ctx.Err() != nil {
			return
		}
		if HasCode(err, api.ErrUnauthorized) {
			emit(SessionClosed{})
			return
		}
		if connected {
			retry = c.minRetry
		}
		// Between half and the full delay, so clients do not all come back at once.
		wait := retry/2 + rand.N(retry/2+1)
		emit(Disconnected{Err: err, Retry: wait})
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
		retry = min(2*retry, c.maxRetry)
	}
}

// cursor is the id of the last event received. Without one, the stream has no past
// to resume from, which is not the same as resuming from 0: that asks for everything.
type cursor struct {
	id    int64
	valid bool
}

// stream opens an SSE connection and moves last forward with each event. It ignores
// events it does not know, so newer servers do not break it.
func (c *Client) stream(ctx context.Context, last *cursor, emit func(Event)) (connected bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(c.idleTimeout, cancel)
	defer idle.Stop()

	path := "/v1/stream"
	if last.valid {
		path += "?after=" + strconv.FormatInt(last.id, 10)
	}
	req, err := c.request(ctx, "GET", path, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "text/event-stream")
	res, err := c.http.Do(req)
	if err != nil {
		return false, networkError(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false, responseError(res)
	}

	lines := bufio.NewScanner(res.Body)
	lines.Buffer(nil, maxEventLine)
	var event, data, id string
	for lines.Scan() {
		idle.Reset(c.idleTimeout)
		line := lines.Text()
		if line == "" {
			if err := dispatch(event, data, id, last, emit); err != nil {
				return true, fmt.Errorf("cannot understand an event from the server: %w", err)
			}
			event, data, id = "", "", ""
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
		case "data":
			data += value
		case "id":
			id = value
		}
	}
	return true, errors.New("the connection dropped")
}

func dispatch(event, data, id string, last *cursor, emit func(Event)) error {
	before := *last
	if id != "" {
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			return err
		}
		if !last.valid || n > last.id {
			*last = cursor{n, true}
		}
	}
	switch event {
	case "channels":
		var list Channels
		if err := json.Unmarshal([]byte(data), &list); err != nil {
			return err
		}
		emit(list)
	case "message":
		var m api.Message
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			return err
		}
		if !before.valid || m.ID > before.id {
			emit(NewMessage{m})
		}
	case "requests":
		var list Requests
		if err := json.Unmarshal([]byte(data), &list); err != nil {
			return err
		}
		emit(list)
	case "private":
		var e api.PrivateEvent
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			return err
		}
		emit(Private{e})
	}
	return nil
}
