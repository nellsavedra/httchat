package private

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/flynn/noise"

	"github.com/nellsavedra/httchat/internal/api"
)

// maxPayload is MAX_PRIVATE_PAYLOAD in server/src/api.ts.
const maxPayload = 40_000

type packet struct{ kind, payload string }

func next(t *testing.T, c *Conversation) packet {
	t.Helper()
	kind, payload, ok := c.Next()
	if !ok {
		t.Fatal("there is nothing to send")
	}
	return packet{kind, payload}
}

func quiet(t *testing.T, all ...*Conversation) {
	t.Helper()
	for i, c := range all {
		if kind, _, ok := c.Next(); ok {
			t.Fatalf("side %d still wants to send %q", i, kind)
		}
	}
}

// invite returns both sides before the second one answers.
func invite(t *testing.T, me, peer string) (a, b *Conversation) {
	t.Helper()
	a, err := Invite(me, peer)
	if err != nil {
		t.Fatal(err)
	}
	return a, invited(t, a, me, peer, next(t, a).payload)
}

func invited(t *testing.T, a *Conversation, me, peer, payload string) *Conversation {
	t.Helper()
	b, err := Invitation(peer, me, a.ID, payload)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func accept(t *testing.T, b *Conversation) packet {
	t.Helper()
	if err := b.Accept(); err != nil {
		t.Fatal(err)
	}
	return next(t, b)
}

// deliver hands over packets until neither side has anything else to say.
func deliver(t *testing.T, a, b *Conversation) (toA, toB []string) {
	t.Helper()
	for range 1000 {
		kindA, payloadA, okA := a.Next()
		if okA {
			if text, ok := b.Receive(kindA, payloadA); ok {
				toB = append(toB, text)
			}
		}
		kindB, payloadB, okB := b.Next()
		if okB {
			if text, ok := a.Receive(kindB, payloadB); ok {
				toA = append(toA, text)
			}
		}
		if !okA && !okB {
			return toA, toB
		}
	}
	t.Fatal("the two sides never stop answering each other")
	return nil, nil
}

func talking(t *testing.T) (a, b *Conversation) {
	t.Helper()
	a, b = invite(t, "ana", "luis")
	if err := b.Accept(); err != nil {
		t.Fatal(err)
	}
	deliver(t, a, b)
	if a.State() != Talking || b.State() != Talking {
		t.Fatalf("states: %v and %v", a.State(), b.State())
	}
	return a, b
}

func TestConversation(t *testing.T) {
	a, b := talking(t)
	if a.Code() != b.Code() || len(a.Code()) != 19 {
		t.Errorf("codes: %q and %q", a.Code(), b.Code())
	}
	var want []string
	for i := range 5 {
		want = append(want, fmt.Sprint("text ", i))
		if !a.Write(want[i]) || !b.Write(want[i]) {
			t.Fatal("it cannot be written")
		}
	}
	toA, toB := deliver(t, a, b)
	if !slices.Equal(toA, want) || !slices.Equal(toB, want) {
		t.Errorf("received %q and %q", toA, toB)
	}
	if a.Unconfirmed()+b.Unconfirmed() != 0 || a.Waiting() || b.Waiting() {
		t.Error("something is left to confirm")
	}
	if c, _ := talking(t); c.Code() == a.Code() || c.ID == a.ID {
		t.Error("two conversations share their keys")
	}
}

// Whatever the network does, everything arrives once and in order.
func TestUnreliableNetwork(t *testing.T) {
	for seed := range uint64(300) {
		r := rand.New(rand.NewPCG(seed, 0))
		a, b := invite(t, "ana", "luis")
		if err := b.Accept(); err != nil {
			t.Fatal(err)
		}
		sides := [2]*Conversation{a, b}
		var wire [2][]packet // on their way to each side
		var want, got [2][]string
		step := func(loss float64) {
			for i, c := range sides {
				other := 1 - i
				if kind, payload, ok := c.Next(); ok {
					for r.Float64() >= loss {
						wire[other] = append(wire[other], packet{kind, payload})
						if r.Float64() >= loss {
							break // otherwise it goes out twice
						}
					}
				}
				if len(wire[i]) > 0 && r.Float64() >= loss {
					// Not always the oldest one.
					at := 0
					if loss > 0 {
						at = r.IntN(len(wire[i]))
					}
					p := wire[i][at]
					wire[i] = slices.Delete(wire[i], at, at+1)
					if text, ok := c.Receive(p.kind, p.payload); ok {
						got[i] = append(got[i], text)
					}
				}
				if r.IntN(4) == 0 {
					c.Retry()
				}
			}
		}
		for n := range 200 {
			i := r.IntN(2)
			text := fmt.Sprint(i, " says ", n)
			if len(want[1-i]) < 10 && sides[i].Write(text) {
				want[1-i] = append(want[1-i], text)
			}
			step(0.4)
		}
		for range 200 {
			step(0)
		}
		for i := range sides {
			if !slices.Equal(got[i], want[i]) || len(want[i]) == 0 {
				t.Fatalf("seed %d, side %d received %q, want %q", seed, i, got[i], want[i])
			}
			if sides[i].Waiting() {
				t.Fatalf("seed %d: side %d is still waiting", seed, i)
			}
		}
	}
}

func TestLostAnswersToTheInvitation(t *testing.T) {
	a, b := invite(t, "ana", "luis")
	accept(t, b) // lost
	quiet(t, a, b)
	a.Retry()
	b.Receive(Open, next(t, a).payload)
	a.Receive(Accept, next(t, b).payload)
	next(t, a) // lost too: a is already talking, but b does not know
	if a.State() != Talking || b.State() != Accepting || b.Write("too early") {
		t.Fatalf("states: %v and %v", a.State(), b.State())
	}
	b.Retry()
	deliver(t, a, b)
	if b.State() != Talking {
		t.Error("it did not recover")
	}
}

// The server makes a handshake with each side, to read everything in between.
func TestServerInTheMiddle(t *testing.T) {
	a, err := Invite("ana", "luis")
	if err != nil {
		t.Fatal(err)
	}
	fakeLuis := invited(t, a, "ana", "luis", next(t, a).payload)
	fakeAna, _ := Invite("ana", "luis")
	fakeAna.ID = a.ID
	fakeAna.handshake, _ = newHandshake(true, "ana", "luis", a.ID)
	msg, _, _, _ := fakeAna.handshake.WriteMessage(nil, nil)
	b := invited(t, a, "ana", "luis", encoding.EncodeToString(msg))
	a.Receive(Accept, accept(t, fakeLuis).payload)
	fakeAna.Receive(Accept, accept(t, b).payload)
	deliver(t, a, fakeLuis)
	deliver(t, fakeAna, b)
	if a.State() != Talking || b.State() != Talking {
		t.Fatal("the attack did not even work")
	}
	if a.Code() == b.Code() {
		t.Error("the code does not reveal it")
	}
}

func TestBothSidesMustAgreeOnWhoIsTalking(t *testing.T) {
	// Aliases are case-insensitive: whoever opens the conversation may type them differently.
	a, err := Invite("Ana", "luis")
	if err != nil {
		t.Fatal(err)
	}
	payload := next(t, a).payload
	b, _ := Invitation("LUIS", "Ana", a.ID, payload)
	a.Receive(Accept, accept(t, b).payload)
	if a.State() != Talking || a.Code() != b.Code() {
		t.Error("the case of the aliases matters")
	}

	for name, other := range map[string][3]string{
		"another sender":        {"luis", "eva", a.ID},
		"another recipient":     {"eva", "ana", a.ID},
		"another conversation":  {"luis", "ana", strings.Repeat("A", 22)},
		"aliases cut elsewhere": {"uis", "anal", a.ID},
	} {
		a, _ := Invite("ana", "luis")
		if other[2] != strings.Repeat("A", 22) {
			other[2] = a.ID
		}
		b, err := Invitation(other[0], other[1], other[2], next(t, a).payload)
		if err != nil {
			t.Fatal(err)
		}
		if a.Receive(Accept, accept(t, b).payload); a.State() != Inviting {
			t.Errorf("%s: the keys match", name)
		}
	}
}

func TestHandshakeHasNoRoomForPayloads(t *testing.T) {
	h, _ := newHandshake(true, "ana", "luis", "id")
	long, _, _, _ := h.WriteMessage(nil, []byte("x"))
	lowOrder := make([]byte, openSize) // a key that gives the same secret to everyone
	for _, bad := range []string{"", "?", encoding.EncodeToString(long), encoding.EncodeToString(long[:31])} {
		if _, err := Invitation("luis", "ana", "id", bad); err == nil {
			t.Errorf("%q is accepted as an invitation", bad)
		}
	}
	if c, err := Invitation("luis", "ana", "id", encoding.EncodeToString(lowOrder)); err != nil || c.Accept() == nil {
		t.Error("a low order key is accepted")
	}

	a, _ := Invite("ana", "luis")
	msg, _ := encoding.DecodeString(next(t, a).payload)
	other, _ := newHandshake(false, "luis", "ana", a.ID)
	if _, _, _, err := other.ReadMessage(nil, msg); err != nil {
		t.Fatal(err)
	}
	withPayload, _, _, _ := other.WriteMessage(nil, []byte("x"))
	if a.Receive(Accept, encoding.EncodeToString(withPayload)); a.State() != Inviting {
		t.Error("an answer with a payload is accepted")
	}
	// A wrong answer does not prevent the right one.
	a.Receive(Accept, encoding.EncodeToString(bytes.Repeat([]byte{7}, acceptSize)))
	a.Receive(Accept, encoding.EncodeToString(make([]byte, acceptSize))) // the low order key again
	b := invited(t, a, "ana", "luis", encoding.EncodeToString(msg))
	if a.Receive(Accept, accept(t, b).payload); a.State() != Talking {
		t.Error("the right answer is not accepted after a wrong one")
	}
}

func TestForgedAndRepeatedPackets(t *testing.T) {
	a, b := talking(t)
	for _, nonce := range []uint64{0, 1, 100, math.MaxUint64 - 1, math.MaxUint64} {
		forged := append(binary.BigEndian.AppendUint64(nil, nonce), make([]byte, 40)...)
		if _, ok := b.Receive(Message, encoding.EncodeToString(forged)); ok {
			t.Error("a forged packet is accepted")
		}
	}
	for _, bad := range []string{"", "?", "AAAA"} {
		b.Receive(Message, bad)
	}
	a.Write("hello")
	p := next(t, a)
	if text, ok := b.Receive(p.kind, p.payload); !ok || text != "hello" {
		t.Fatal("after the forged packets, the real ones do not get in")
	}
	next(t, b) // the confirmation, which gets lost
	if _, ok := b.Receive(p.kind, p.payload); ok {
		t.Error("a repeated packet is accepted")
	}
	quiet(t, b) // it does not even get an answer, unlike a repeated text in a new packet
	a.Retry()
	// Nor can one's own packets come back as if they were from the other side.
	if _, ok := a.Receive(p.kind, p.payload); ok {
		t.Error("a packet is accepted by whoever sent it")
	}
	// The kinds for conversations without keys change nothing here.
	for _, kind := range []string{Open, Close, "other"} {
		b.Receive(kind, "")
	}
	if b.State() != Talking {
		t.Errorf("state %v", b.State())
	}
	if toA, _ := deliver(t, a, b); len(toA) > 0 || a.Unconfirmed() > 0 {
		t.Error("the text was not confirmed")
	}
}

func TestOnlyOneDeviceGetsTheConversation(t *testing.T) {
	a, one := invite(t, "ana", "luis")
	a.Retry()
	payload := next(t, a).payload
	two, three := invited(t, a, "ana", "luis", payload), invited(t, a, "ana", "luis", payload)
	first, second := accept(t, one), accept(t, two) // both accept; three does not answer
	a.Receive(first.kind, first.payload)
	a.Receive(second.kind, second.payload)
	// A packet from the device that lost, before the first one from the other.
	two.Retry()
	two.state = Talking
	two.Write("from the wrong device")
	wrong := next(t, two)
	two.state = Accepting
	if _, ok := a.Receive(wrong.kind, wrong.payload); ok || a.State() != Talking {
		t.Error("the other device breaks the conversation")
	}
	p := next(t, a)
	for _, c := range []*Conversation{one, two, three} {
		c.Receive(p.kind, p.payload)
	}
	if one.State() != Talking {
		t.Errorf("the device that answered first: state %v", one.State())
	}
	for i, c := range []*Conversation{two, three} {
		if c.State() != Closed || c.Reason() != Elsewhere || c.out != nil {
			t.Errorf("device %d: state %v, reason %v", i+2, c.State(), c.Reason())
		}
		quiet(t, c)
	}
}

func TestClosing(t *testing.T) {
	a, b := talking(t)
	a.Write("not confirmed")
	a.Close()
	p := next(t, a)
	if p.kind != Message {
		t.Errorf("with keys, it closes with a packet of type %q", p.kind)
	}
	if b.Receive(p.kind, p.payload); b.State() != Closed || b.Reason() != ByPeer {
		t.Errorf("state %v, reason %v", b.State(), b.Reason())
	}
	if a.Unconfirmed() != 1 || b.Unconfirmed() != 0 {
		t.Errorf("unconfirmed: %d and %d", a.Unconfirmed(), b.Unconfirmed())
	}
	for _, c := range []*Conversation{a, b} {
		quiet(t, c)
		if c.in != nil || c.out != nil || c.handshake != nil || c.unconfirmed != nil {
			t.Error("the keys or the texts are still there")
		}
		if c.Write("hello") || c.Waiting() {
			t.Error("it can still be used")
		}
		c.Receive(p.kind, p.payload)
		c.Retry()
		c.Close()
		quiet(t, c)
	}

	// Without keys: withdrawing an invitation, and declining one.
	for _, aCloses := range []bool{true, false} {
		a, b := invite(t, "ana", "luis")
		if !aCloses {
			a, b = b, a
		}
		a.Close()
		p := next(t, a)
		if b.Receive(p.kind, p.payload); p.kind != Close || b.State() != Closed || b.Reason() != ByPeer {
			t.Errorf("packet %q, state %v, reason %v", p.kind, b.State(), b.Reason())
		}
		quiet(t, a, b)
	}
}

// Otherwise someone could say something and vanish before the code is on screen.
func TestClosingCannotCarryAText(t *testing.T) {
	a, b := invite(t, "ana", "luis")
	a.Receive(Accept, accept(t, b).payload)
	if _, ok := b.Receive(Message, a.seal(frame{Seq: 1, Text: "a lie", Close: true})); ok || b.State() != Closed {
		t.Errorf("text accepted: %v, state %v", ok, b.State())
	}
}

func TestExactlyOneInvitationStands(t *testing.T) {
	for _, pair := range [][2]string{{"ana", "luis"}, {"Luis", "ana"}, {"ANA", "ana2"}, {"a_", "A-"}} {
		if KeepsInvitation(pair[0], pair[1]) == KeepsInvitation(strings.ToUpper(pair[1]), pair[0]) {
			t.Errorf("%q do not agree", pair)
		}
	}
}

func TestPacketsHideTheTextAndFitInARequest(t *testing.T) {
	a, b := talking(t)
	a.Write("very-private-text")
	raw, err := base64.RawURLEncoding.DecodeString(next(t, a).payload)
	if err != nil || bytes.Contains(raw, []byte("private")) {
		t.Errorf("packet: %q, %v", raw, err)
	}
	a.Retry()
	deliver(t, a, b)
	for _, char := range []string{"a", "<", "\x01", " ", "🙂", "\xff"} {
		long := strings.Repeat(char, api.MaxMessageRunes)
		a.Write(long)
		p := next(t, a)
		if len(p.payload) > maxPayload {
			t.Errorf("%d characters %q take %d bytes", api.MaxMessageRunes, char, len(p.payload))
		}
		if text, ok := b.Receive(p.kind, p.payload); !ok || text != strings.ToValidUTF8(long, "�") && char != "\xff" {
			t.Errorf("%q arrives changed", char)
		}
		deliver(t, a, b)
	}
}

// Keeps the suite from changing by accident: both sides have to use the same one.
func TestSuite(t *testing.T) {
	if name := string(suite.Name()); name != "25519_ChaChaPoly_BLAKE2s" || noise.HandshakeNN.Name != "NN" {
		t.Error(name)
	}
}
