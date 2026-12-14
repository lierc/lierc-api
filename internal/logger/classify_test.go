package logger

import (
	"reflect"
	"testing"

	"github.com/lierc/lierc/pkg/ircwire"
)

func TestLogType(t *testing.T) {
	tests := []struct {
		name    string
		command string
		tags    map[string]string
		want    logKind
	}{
		{"privmsg", "PRIVMSG", nil, logTarget},
		// liercd's connection status line (Connected, Reconnecting in…)
		{"connection status", "000", nil, logStatus},
		{"reaction", "TAGMSG", map[string]string{"+draft/reply": "m1", "+draft/react": "👍"}, logTarget},
		{"unreaction", "TAGMSG", map[string]string{"+draft/reply": "m1", "+draft/unreact": "👍"}, logTarget},
		{"typing", "TAGMSG", map[string]string{"+typing": "active"}, logPass},
		{"draft typing", "TAGMSG", map[string]string{"+draft/typing": "paused"}, logPass},
		{"no tags", "TAGMSG", nil, logPass},
		{"nick", "NICK", nil, logSkip},
		{"motd", "372", nil, logStatus},
		{"sasl numeric", "903", nil, logStatus},
		{"error numeric", "433", nil, logStatus},
		{"other numeric", "353", nil, logPass},
		{"server notice", "NOTICE", nil, logStatus},
		{"part", "PART", nil, logTarget},
		{"connect", "CONNECT", nil, logStatus},
		{"quit", "QUIT", nil, logSkip},
		{"unknown", "PONG", nil, logPass},
	}

	for _, tt := range tests {
		m := &ircwire.IRCMessage{Command: tt.command, Tags: tt.tags, Params: []string{"#chan"}}
		if got := logType(m); got != tt.want {
			t.Errorf("%s: logType = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestRouteChat(t *testing.T) {
	msg := func(command, from string, direct, self bool, params ...string) *ircwire.IRCMessage {
		return &ircwire.IRCMessage{
			Command: command,
			Params:  params,
			Direct:  direct,
			Prefix:  &ircwire.IRCPrefix{Name: from, Self: self},
		}
	}

	tests := []struct {
		name string
		m    *ircwire.IRCMessage
		want route
	}{
		{"channel message", msg("PRIVMSG", "bob", false, false, "#Chan", "hi"), route{logTarget, []string{"#Chan"}, false}},
		{"private message to me", msg("PRIVMSG", "bob", true, false, "me", "hi"), route{logTarget, []string{"bob"}, true}},
		{"my own private message", msg("PRIVMSG", "me", false, true, "bob", "hi"), route{logTarget, []string{"bob"}, false}},
		{"private notice", msg("NOTICE", "NickServ", true, false, "me", "hello"), route{logTarget, []string{"NickServ"}, true}},
		{"server notice", msg("NOTICE", "server", false, false, "*", "hello"), route{logStatus, []string{"status"}, false}},
		{"motd", msg("372", "server", false, false, "me", "welcome"), route{logStatus, []string{"status"}, false}},
		{"error numeric", msg("433", "server", false, false, "me", "nick", "in use"), route{logStatus, []string{"status"}, false}},
		{"join", msg("JOIN", "bob", false, false, "#chan"), route{logTarget, []string{"#chan"}, false}},
		{"channel mode", msg("MODE", "bob", false, false, "#chan", "+o", "me"), route{logTarget, []string{"#chan"}, false}},
		{"& channel mode", msg("MODE", "bob", false, false, "&local", "+t"), route{logTarget, []string{"&local"}, false}},
		{"user mode from the server", msg("MODE", "irc.example", false, false, "me", "+o"), route{logStatus, []string{"status"}, false}},
		{"own user mode", msg("MODE", "me", false, true, "me", "+ix"), route{logStatus, []string{"status"}, false}},
		{"nick", msg("NICK", "bob", false, false, "robert"), route{kind: logSkip}},
		{"typing", &ircwire.IRCMessage{Command: "TAGMSG", Params: []string{"#chan"}, Tags: map[string]string{"+typing": "active"}, Prefix: &ircwire.IRCPrefix{Name: "bob"}}, route{kind: logPass}},
		{"unknown", msg("PONG", "server", false, false, "x"), route{kind: logPass}},
	}

	for _, tt := range tests {
		if got := routeChat(tt.m, nil); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: routeChat = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// NICK and QUIT come with the channels they belong in, and go in those;
// with none, they're passed on, unstored.
func TestRouteChatChannels(t *testing.T) {
	quit := &ircwire.IRCMessage{Command: "QUIT", Params: []string{"bye"}, Prefix: &ircwire.IRCPrefix{Name: "bob"}}
	if got, want := routeChat(quit, []string{"#a", "#B"}), (route{logTarget, []string{"#a", "#B"}, false}); !reflect.DeepEqual(got, want) {
		t.Errorf("with channels: %+v, want %+v", got, want)
	}
	if got, want := routeChat(quit, []string{}), (route{kind: logPass}); !reflect.DeepEqual(got, want) {
		t.Errorf("no channels: %+v, want %+v", got, want)
	}
}

// Every welcome, user count and MOTD numeric goes to the status panel;
// neighbouring numerics don't.
func TestLogTypeStatusNumerics(t *testing.T) {
	for _, c := range []string{"001", "002", "003", "004", "005", "250", "251", "252", "253", "254", "255",
		"265", "266", "372", "375", "376"} {
		if k := logType(&ircwire.IRCMessage{Command: c}); k != logStatus {
			t.Errorf("%s: %s, want status", c, k)
		}
	}
	for _, c := range []string{"006", "256", "264", "267", "371", "373", "374", "377"} {
		if k := logType(&ircwire.IRCMessage{Command: c}); k != logPass {
			t.Errorf("%s: %s, want pass", c, k)
		}
	}
}
