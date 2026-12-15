package logger

import (
	"strings"

	"github.com/lierc/lierc/pkg/ircwire"
)

// logKind is how a message from the chats topic is handled.
type logKind int

const (
	// publish it live, but don't store it
	logPass logKind = iota
	// drop it entirely (NICK and QUIT without their channels, from older liercd)
	logSkip
	// store it under the channel, or nick, it was sent to
	logTarget
	// store it under the connection's status panel
	logStatus
)

// for test failures and logging
func (k logKind) String() string {
	switch k {
	case logPass:
		return "pass"
	case logSkip:
		return "skip"
	case logTarget:
		return "target"
	case logStatus:
		return "status"
	}
	return "unknown"
}

// the channel name status messages are stored under: "*", which no nick or
// channel can be (a nick named status has its own conversation)
const statusChannel = "*"

// isChannel reports whether name is a channel's: it starts with one of the
// usual channel types (#, &, + or !); a nick can't.
func isChannel(name string) bool {
	return name != "" && strings.ContainsRune("#&+!", rune(name[0]))
}

func logType(m *ircwire.IRCMessage) logKind {
	switch m.Command {
	case "TAGMSG":
		// also carries typing notifications, which are only useful
		// live; reactions are the only ones worth keeping
		if isReaction(m) {
			return logTarget
		}
		return logPass

	case "PRIVMSG", "JOIN", "PART", "TOPIC":
		return logTarget

	// a channel's mode goes in the channel; a user mode (the target is
	// a nick: the server opering us, our own +ix) in the status window,
	// not a conversation named after the nick
	case "MODE":
		if len(m.Params) > 0 && isChannel(m.Params[0]) {
			return logTarget
		}
		return logStatus

	case "NOTICE":
		if m.Direct {
			return logTarget
		}
		return logStatus

	// older liercd also sent these plainly; they come with their
	// channels now, and are routed by those (routeChat)
	case "NICK", "QUIT":
		return logSkip

	// 000 is liercd's connection status line (Connected, Reconnecting
	// in 30s, …); CONNECT and DISCONNECT are the older form
	case "000", "ERROR", "CONNECT", "DISCONNECT",
		// welcome
		ircwire.RPL_WELCOME, ircwire.RPL_YOURHOST, ircwire.RPL_CREATED,
		ircwire.RPL_MYINFO, ircwire.RPL_ISUPPORT,
		// user counts
		ircwire.RPL_STATSCONN, ircwire.RPL_LUSERCLIENT, ircwire.RPL_LUSEROP,
		ircwire.RPL_LUSERUNKNOWN, ircwire.RPL_LUSERCHANNELS, ircwire.RPL_LUSERME,
		ircwire.RPL_LOCALUSERS, ircwire.RPL_GLOBALUSERS,
		// MOTD
		ircwire.RPL_MOTD, ircwire.RPL_MOTDSTART, ircwire.RPL_ENDOFMOTD:
		return logStatus
	}

	// other errors (4xx, 5xx) and 9xx (SASL) numerics
	if c := m.Command[0]; c == '4' || c == '5' || c == '9' {
		return logStatus
	}
	return logPass
}

func isReaction(m *ircwire.IRCMessage) bool {
	_, react := m.Tags["+draft/react"]
	_, unreact := m.Tags["+draft/unreact"]
	return react || unreact
}

// route is what to do with a message from the chats topic.
type route struct {
	kind logKind
	// the channels to store it under, in order (lowercased when stored)
	channels []string
	// it's a private message from someone else, so the conversation
	// with its one channel (their nick) is recorded too
	private bool
}

// routeChat routes m. channels are the ones liercd sent it with (NICK and
// QUIT, which belong in every channel the nick shares); nil for any other
// line, which goes in the one channel it names, or status.
func routeChat(m *ircwire.IRCMessage, channels []string) route {
	if channels != nil {
		if len(channels) == 0 {
			return route{kind: logPass} // a nick in no channel: live only
		}
		return route{kind: logTarget, channels: channels}
	}
	switch kind := logType(m); kind {
	case logTarget:
		if m.Direct && !m.Prefix.Self {
			return route{kind: kind, channels: []string{m.Prefix.Name}, private: true}
		}
		return route{kind: kind, channels: []string{m.Params[0]}}
	case logStatus:
		return route{kind: kind, channels: []string{statusChannel}}
	default:
		return route{kind: kind}
	}
}
