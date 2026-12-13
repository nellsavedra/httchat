// Package private is the protocol of private conversations between two people. It
// keeps everything in memory and does no I/O: the caller carries the packets to
// the other side, through a server that can read them, lose them, repeat them or
// make them up.
//
// The keys come from a Noise handshake (NN_25519_ChaChaPoly_BLAKE2s) with a
// temporary key on each side. Nothing in it proves who is at the other end: for
// that, both people compare the code that comes out of the handshake.
package private

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"

	"github.com/flynn/noise"
)

// Kinds of packet. Open and Accept are the two halves of the handshake, and
// Message is everything encrypted. Close is only for conversations without keys:
// from then on closing is encrypted too, so the server cannot fake it to make
// people start over without comparing the code again.
const (
	Open    = "open"
	Accept  = "accept"
	Message = "message"
	Close   = "close"
)

type State int

const (
	Inviting  State = iota // waiting for the other person to accept
	Invited                // the other person is waiting for us to accept
	Accepting              // we accepted, and nothing encrypted has arrived yet
	Talking
	Closed
)

// Reason says why a conversation is closed.
type Reason int

const (
	ByUs Reason = iota
	ByPeer
	Elsewhere // answered on another of our devices
)

const (
	// Exact sizes, so that no payload can be added to the handshake: with one, a
	// server in the middle could look for a matching code much faster.
	openSize   = 32      // a public key
	acceptSize = 32 + 16 // a public key and the authentication tag

	nonceSize = 8
	idSize    = 16
	codeSize  = 10 // 80 bits, see Code
)

var (
	suite    = noise.NewCipherSuite(noise.DH25519, noise.CipherChaChaPoly, noise.HashBLAKE2s)
	encoding = base64.RawURLEncoding.Strict()

	errInvalid = errors.New("the invitation is not valid")
)

// Conversation is one side of a private conversation. It is not safe for
// concurrent use.
type Conversation struct {
	ID   string
	Peer string // alias of the other person

	state     State
	reason    Reason
	initiator bool
	handshake *noise.HandshakeState
	first     string // our half of the handshake, repeated until it gets an answer
	code      string

	out, in   *noise.CipherState
	nextNonce uint64 // lowest one accepted: the nonces that arrive always go up

	// Only one text travels at a time. It is repeated, each time as a different
	// packet, until the other side confirms it.
	unconfirmed []string
	confirmed   uint64 // texts of ours that the other side has
	received    uint64 // texts of theirs that we have
	lost        int    // texts that were still unconfirmed when it was closed

	due bool // Next has something to send
}

// frame is what goes encrypted inside a Message packet.
type frame struct {
	Ack   uint64 `json:"ack"`           // texts received so far
	Seq   uint64 `json:"seq,omitempty"` // number of Text, starting at 1; 0 if there is none
	Text  string `json:"text,omitempty"`
	Close bool   `json:"close,omitempty"`
}

// Invite starts a conversation.
func Invite(me, peer string) (*Conversation, error) {
	id := make([]byte, idSize)
	rand.Read(id) // never fails
	c := &Conversation{ID: encoding.EncodeToString(id), Peer: peer, state: Inviting, initiator: true, due: true}
	var err error
	if c.handshake, err = newHandshake(true, me, peer, c.ID); err != nil {
		return nil, err
	}
	msg, _, _, err := c.handshake.WriteMessage(nil, nil)
	c.first = encoding.EncodeToString(msg)
	return c, err
}

// Invitation is the conversation that arrives in an Open packet. Nothing is sent
// until it is accepted.
func Invitation(me, peer, id, payload string) (*Conversation, error) {
	msg, err := encoding.DecodeString(payload)
	if err != nil || len(msg) != openSize {
		return nil, errInvalid
	}
	c := &Conversation{ID: id, Peer: peer, state: Invited}
	if c.handshake, err = newHandshake(false, me, peer, id); err != nil {
		return nil, err
	}
	if _, _, _, err = c.handshake.ReadMessage(nil, msg); err != nil {
		return nil, errInvalid
	}
	return c, nil
}

// newHandshake ties the keys to this conversation and these two people, in this
// order: if the server tells each side a different story, the keys do not match.
func newHandshake(initiator bool, me, peer, id string) (*noise.HandshakeState, error) {
	from, to := me, peer
	if !initiator {
		from, to = peer, me
	}
	// Aliases are case-insensitive, and never contain the separator.
	prologue := strings.Join([]string{"httchat private 1", strings.ToLower(from), strings.ToLower(to), id}, "\x00")
	return noise.NewHandshakeState(noise.Config{
		CipherSuite: suite,
		Pattern:     noise.HandshakeNN,
		Initiator:   initiator,
		Prologue:    []byte(prologue),
	})
}

// KeepsInvitation settles what happens when two people invite each other at the
// same time: it is true for the one whose invitation stands. The other one has to
// accept it.
func KeepsInvitation(me, peer string) bool {
	return strings.ToLower(me) < strings.ToLower(peer)
}

func (c *Conversation) State() State   { return c.state }
func (c *Conversation) Reason() Reason { return c.reason }

// Code is the same on both sides only if nobody is in the middle. It is 80 bits of
// the hash of the handshake. To fake it, the server has to find a key that gives
// the exact code the other person already has, which takes about 2^80 tries while
// they wait.
func (c *Conversation) Code() string { return c.code }

// Unconfirmed is the number of texts that the other side may not have, or may not
// have had when the conversation was closed.
func (c *Conversation) Unconfirmed() int { return len(c.unconfirmed) + c.lost }

// Waiting reports whether something sent needs an answer. If it takes too long,
// call Retry.
func (c *Conversation) Waiting() bool {
	return c.state == Inviting || c.state == Accepting || len(c.unconfirmed) > 0
}

// Retry sends again whatever has no answer yet.
func (c *Conversation) Retry() { c.due = c.due || c.Waiting() }

// Accept answers an invitation.
func (c *Conversation) Accept() error {
	if c.state != Invited {
		return errInvalid
	}
	msg, in, out, err := c.handshake.WriteMessage(nil, nil)
	if err != nil {
		return err
	}
	c.first = encoding.EncodeToString(msg)
	c.start(in, out)
	c.state, c.due = Accepting, true
	return nil
}

func (c *Conversation) start(in, out *noise.CipherState) {
	c.in, c.out = in, out
	c.code = formatCode(c.handshake.ChannelBinding())
	c.handshake = nil
}

func formatCode(hash []byte) string {
	s := base32.StdEncoding.EncodeToString(hash[:codeSize])
	return strings.Join([]string{s[:4], s[4:8], s[8:12], s[12:]}, "-")
}

// Write queues a text. It returns false if there is nobody to send it to.
func (c *Conversation) Write(text string) bool {
	if c.state != Talking {
		return false
	}
	c.unconfirmed = append(c.unconfirmed, text)
	// If there is another one on its way, its confirmation will send this one.
	c.due = c.due || len(c.unconfirmed) == 1
	return true
}

// Close ends the conversation on this side. Next returns one last packet, to tell
// the other side, and then the keys are gone.
func (c *Conversation) Close() {
	if c.state == Closed {
		return
	}
	c.state, c.reason, c.due = Closed, ByUs, true
	c.lost, c.unconfirmed = len(c.unconfirmed), nil
}

// end closes the conversation without telling the other side.
func (c *Conversation) end(reason Reason) {
	c.state, c.reason, c.due = Closed, reason, false
	c.lost = len(c.unconfirmed)
	c.forget()
}

func (c *Conversation) forget() {
	c.handshake, c.in, c.out, c.unconfirmed = nil, nil, nil, nil
}

// Next returns the next packet to send, if there is one. A packet that could not
// be delivered is not sent again: call Retry.
func (c *Conversation) Next() (kind, payload string, ok bool) {
	if !c.due {
		return "", "", false
	}
	c.due = false
	switch c.state {
	case Inviting:
		return Open, c.first, true
	case Accepting:
		return Accept, c.first, true
	case Closed:
		defer c.forget()
		if c.out == nil {
			return Close, "", true
		}
		return Message, c.seal(frame{Ack: c.received, Close: true}), true
	}
	f := frame{Ack: c.received}
	if len(c.unconfirmed) > 0 {
		f.Seq, f.Text = c.confirmed+1, c.unconfirmed[0]
	}
	return Message, c.seal(f), true
}

// seal puts the nonce in front, because the packets that get lost leave gaps
// (section 11.4 of the Noise specification).
func (c *Conversation) seal(f frame) string {
	text, err := json.Marshal(f)
	if err != nil {
		panic(err) // a frame always has a JSON form
	}
	packet := binary.BigEndian.AppendUint64(nil, c.out.Nonce())
	packet, err = c.out.Encrypt(packet, nil, text)
	if err != nil {
		panic(err) // only after 2^64 packets
	}
	return encoding.EncodeToString(packet)
}

func (c *Conversation) unseal(payload string) (f frame, ok bool) {
	packet, err := encoding.DecodeString(payload)
	if err != nil || len(packet) < nonceSize {
		return f, false
	}
	nonce := binary.BigEndian.Uint64(packet)
	if nonce < c.nextNonce {
		return f, false
	}
	c.in.SetNonce(nonce)
	text, err := c.in.Decrypt(nil, nil, packet[nonceSize:])
	if err != nil {
		return f, false
	}
	// Only now: otherwise a made-up packet could block all the real ones.
	c.nextNonce = nonce + 1
	return f, json.Unmarshal(text, &f) == nil
}

// Receive handles a packet from the other side, and returns the text if it brings
// a new one. The caller has checked that it comes from Peer and is for this ID.
func (c *Conversation) Receive(kind, payload string) (text string, ok bool) {
	switch kind {
	case Open:
		// Repeated because our answer has not arrived.
		c.due = c.due || c.state == Accepting
	case Accept:
		switch {
		case c.state == Inviting:
			c.accepted(payload)
		case c.state == Talking && c.initiator:
			// Either our first packet has not arrived, or another device of theirs has
			// accepted too. Any packet tells both what they need to know.
			c.due = true
		}
	case Message:
		return c.message(payload)
	case Close:
		if c.state != Talking && c.state != Closed {
			c.end(ByPeer)
		}
	}
	return "", false
}

func (c *Conversation) accepted(payload string) {
	msg, err := encoding.DecodeString(payload)
	if err != nil || len(msg) != acceptSize {
		return
	}
	// Noise does not recover from a bad key, and the right answer may come later.
	if _, err := suite.DH(c.handshake.LocalEphemeral().Private, msg[:openSize]); err != nil {
		return
	}
	_, out, in, err := c.handshake.ReadMessage(nil, msg)
	if err != nil {
		return
	}
	c.start(in, out)
	// Something has to be sent now: the other side waits for it to start.
	c.state, c.due = Talking, true
}

func (c *Conversation) message(payload string) (text string, ok bool) {
	switch c.state {
	case Inviting, Closed:
		return "", false
	case Invited:
		c.end(Elsewhere)
		return "", false
	}
	f, ok := c.unseal(payload)
	if !ok {
		// Before the first valid packet, it is for the device that did get the
		// conversation. After that, it can only be noise.
		if c.state == Accepting {
			c.end(Elsewhere)
		}
		return "", false
	}
	c.state = Talking
	if len(c.unconfirmed) > 0 && f.Ack > c.confirmed {
		c.unconfirmed = c.unconfirmed[1:]
		c.confirmed++
		c.due = c.due || len(c.unconfirmed) > 0
	}
	if f.Close {
		// Never with a text: it would be shown without the code having been seen.
		c.end(ByPeer)
		return "", false
	}
	if f.Seq > 0 {
		c.due = true // confirm it, also when repeated: our confirmation may be what got lost
	}
	if f.Seq == c.received+1 {
		c.received++
		return f.Text, true
	}
	return "", false
}
