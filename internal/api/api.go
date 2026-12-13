// Package api defines the JSON types of the API. The server has its own copy in
// server/src/api.ts: if you change something here, change it there too.
package api

import "time"

// Version of the API this client speaks. It goes up when older clients stop working
// with newer servers, and only then.
const Version = 1

// ServerName is what an httchat server says it is.
const ServerName = "httchat"

// ServerInfo tells a client whether it can talk to a server. It has to stay the same
// in every version.
type ServerInfo struct {
	Name string `json:"name"`
	API  int    `json:"api"`
	// Version is the release of the server, only to tell people. Clients look at API.
	Version string `json:"version,omitempty"`
}

// GeneralChannel is the channel everyone joins when they pick an alias.
const GeneralChannel = "general"

// MaxMessageRunes is the maximum length of a message, in characters.
const MaxMessageRunes = 4000

type CodeRequest struct {
	Email string `json:"email"`
}

type LoginRequest struct {
	Email  string `json:"email"`
	Code   string `json:"code"`
	Device string `json:"device"`
}

type LoginResponse struct {
	Token string `json:"token"`
	User  User   `json:"user"`
}

// User is what each person sees of their own account. Alias is empty until they
// pick one.
type User struct {
	Alias string `json:"alias"`
	Admin bool   `json:"admin"`
}

// AdmissionRequest is someone who has tried to log in and waits for the admin to
// let them in. Only the admin receives these.
type AdmissionRequest struct {
	Email     string    `json:"email"`
	Requested time.Time `json:"requested"`
}

// Admission is the decision of the admin. The person is named by one of the two:
// the admin only knows the email of those who ask to join.
type Admission struct {
	Email  string `json:"email,omitempty"`
	Alias  string `json:"alias,omitempty"`
	Accept bool   `json:"accept"`
}

type AliasRequest struct {
	Alias string `json:"alias"`
}

type Session struct {
	ID       int64     `json:"id"`
	Device   string    `json:"device"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"last_used"`
	Current  bool      `json:"current"`
}

type MessageRequest struct {
	Text string `json:"text"`
}

type MessageResponse struct {
	ID int64 `json:"id"`
}

// Message carries the sender's alias, never their email. If Deletes is not zero, it
// has no text: it says that Alias has deleted the message with that id.
type Message struct {
	ID      int64     `json:"id"`
	Channel string    `json:"channel"`
	Alias   string    `json:"alias"`
	Text    string    `json:"text"`
	Created time.Time `json:"created"`
	Deletes int64     `json:"deletes"`
}

// ReadRequest says which is the last message the user has seen in a channel.
type ReadRequest struct {
	ID int64 `json:"id"`
}

// Channel is a channel the user can see. Owner is empty for channels that belong
// to nobody, like #general. LastRead is the last message the user has seen, on any
// of their devices.
type Channel struct {
	Name     string `json:"name"`
	Private  bool   `json:"private"`
	Owner    string `json:"owner"`
	Member   bool   `json:"member"`
	LastRead int64  `json:"last_read"`
}

type ChannelRequest struct {
	Name    string `json:"name"`
	Private bool   `json:"private"`
}

type Member struct {
	Alias  string `json:"alias"`
	Owner  bool   `json:"owner"`
	Online bool   `json:"online"`
}

// PrivateRequest is a step of a private conversation; see package private.
type PrivateRequest struct {
	Conversation string `json:"conversation"`
	Kind         string `json:"kind"`
	Payload      string `json:"payload"`
}

// PrivateEvent is a step that comes from someone else. The server guarantees From.
type PrivateEvent struct {
	From string `json:"from"`
	PrivateRequest
}

// The error codes the client needs to tell apart.
const (
	ErrUnauthorized    = "unauthorized"
	ErrAliasAlreadySet = "alias_already_set"
	ErrOffline         = "offline"
)

type Error struct {
	Code    string `json:"error"`
	Message string `json:"message"`
}
