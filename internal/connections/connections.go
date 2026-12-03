// Package connections creates, edits, saves and deletes a user's IRC
// connections: the row, liercd, and telling the user's open tabs. The
// order of steps is where the care is.
package connections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lierc/lierc-api/internal/connconfig"
	"github.com/lierc/lierc-api/internal/db"
	"github.com/lierc/lierc-api/internal/ids"
	"github.com/lierc/lierc-api/internal/liercd"
	"github.com/lierc/lierc-api/internal/respond"
)

// UserError is a problem to show the user.
type UserError struct{ Msg string }

func (e *UserError) Error() string { return e.Msg }

// IsUserError is err's message for the user, if it has one.
func IsUserError(err error) (string, bool) {
	var ue *UserError
	if errors.As(err, &ue) {
		return ue.Msg, true
	}
	return "", false
}

func userError(msg string) error { return &UserError{strings.TrimRight(msg, "\r\n")} }

var errInvalid = &UserError{"Invalid connection settings"}

// Service does the work, through the database, liercd, and Announce,
// which tells the owner's open streams (the stream server, in memory).
type Service struct {
	DB               db.Store
	Liercd           *liercd.Client
	Announce         func(ctx context.Context, c db.ConnectionChange)
	NotifyHighlights func(ctx context.Context) error
	CheckHost        func(ctx context.Context, host string, port int) error
	// Limit is how many connections a user can have.
	Limit int
}

// NotifyHighlights tells the logger's notifier, a separate process, to
// reload highlight words.
func NotifyHighlights(d db.Store) func(ctx context.Context) error {
	return d.NotifyHighlights
}

// stepTimeout bounds a create, edit, save or delete.
const stepTimeout = time.Minute

// detached is ctx without its cancellation, bounded by stepTimeout: once
// started, the steps finish even if the browser goes away.
// A cancelled request mustn't stop an undo, or leave a destroyed
// connection un-recreated.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), stepTimeout)
}

// newID makes connection ids; tests fix it.
var newID = ids.New

// object decodes raw as a JSON object, or fails with errInvalid.
func object(raw []byte) (map[string]any, error) {
	v, err := connconfig.Decode(raw)
	if m, ok := v.(map[string]any); err == nil && ok {
		return m, nil
	}
	return nil, errInvalid
}

// clean is Clean plus the host check, with problems for the user.
func (s *Service) clean(ctx context.Context, raw []byte) (map[string]any, error) {
	config, err := connconfig.Clean(raw)
	if err != nil {
		return nil, userError(err.Error())
	}
	if err := s.CheckHost(ctx, config["Host"].(string), config["Port"].(int)); err != nil {
		return nil, userError(err.Error())
	}
	return config, nil
}

// liercd posts body to liercd's path and returns the status, or a user
// error with the reason when liercd can't be reached.
func (s *Service) liercd(ctx context.Context, path string, body []byte) (*liercd.Response, error) {
	res, err := s.Liercd.Do(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, userError(err.Error())
	}
	return res, nil
}

func (s *Service) announce(ctx context.Context, user, id, action string) {
	s.Announce(ctx, db.ConnectionChange{User: user, Connection: id, Action: action})
}

// Create saves a new connection and starts it in liercd. The row is saved first: which liercd it goes to is
// looked up from the row, and the stream sends its first events to whoever
// the row says owns it. The create is announced before liercd connects, so
// the owner's tabs have it before its first status can arrive; a create
// liercd refuses is deleted and announced as deleted again.
func (s *Service) Create(ctx context.Context, user string, raw []byte) (string, error) {
	ctx, cancel := detached(ctx)
	defer cancel()
	if _, err := object(raw); err != nil {
		return "", err
	}
	config, err := s.clean(ctx, raw)
	if err != nil {
		return "", err
	}
	body, err := respond.Marshal(config)
	if err != nil {
		return "", err
	}
	id := newID()
	saved, err := s.DB.SaveConnectionLimited(ctx, id, user, body, s.Limit)
	if err != nil {
		return "", err
	}
	if !saved {
		return "", userError(fmt.Sprintf("You can have at most %d connections", s.Limit))
	}
	s.announce(ctx, user, id, "create")

	res, err := s.liercd(ctx, id+"/create", body)
	if err == nil && res.Status != http.StatusOK {
		err = userError(string(res.Body))
	}
	if err != nil {
		if derr := s.DB.DeleteConnection(ctx, id); derr != nil {
			return "", derr
		}
		s.announce(ctx, user, id, "delete")
		return "", err
	}
	return id, s.NotifyHighlights(ctx)
}

// CreateDefault adds the signup network. It
// differs from Create in exactly these ways: the config is saved as given
// (no Clean, no limit, no host check), nothing is announced, and the row
// stays when liercd fails; the stream re-creates it when the
// user next connects. On a liercd failure the id comes back with the error.
func (s *Service) CreateDefault(ctx context.Context, user string, config map[string]any) (string, error) {
	ctx, cancel := detached(ctx)
	defer cancel()
	body, err := respond.Marshal(config)
	if err != nil {
		return "", err
	}
	id := newID()
	if err := s.DB.SaveConnection(ctx, id, user, body); err != nil {
		return "", err
	}
	if err := s.NotifyHighlights(ctx); err != nil {
		return id, err
	}
	res, err := s.liercd(ctx, id+"/create", body)
	if err == nil && res.Status != http.StatusOK {
		err = userError(string(res.Body))
	}
	return id, err
}

// savedObject is a stored config as an object, or empty.
func savedObject(raw []byte) map[string]any {
	v, _ := connconfig.Decode(raw)
	m, ok := v.(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return m
}

// edited is the request's settings for an existing connection, with the
// saved channel list. Channels are only set
// when a connection is created; after that, joining and leaving change
// them. A request without a nick keeps the saved one, which isn't
// re-checked, so an old nick today's rules refuse can't block an edit.
// The browser never gets the saved password (the reads say only HasPass),
// so a missing or empty Pass keeps it, null removes it, and any other
// replaces it. The address is checked (CheckHost) when check is set or it differs from
// the saved one, so a saved address that no longer resolves can't block
// saving the rest.
func (s *Service) edited(ctx context.Context, raw []byte, saved map[string]any, check bool) (map[string]any, error) {
	params, err := object(raw)
	if err != nil {
		return nil, err
	}
	nick, _ := saved["Nick"].(string)
	delete(params, "Channels")
	pass, hasPass := params["Pass"]
	keepPass := !hasPass || pass == ""
	if hasPass && pass == nil {
		delete(params, "Pass")
	}
	given, _ := params["Nick"].(string)
	keep := nick != "" && (params["Nick"] == nil || given == "")
	if keep {
		params["Nick"] = "placeholder"
	}
	rebuilt, err := json.Marshal(params)
	if err != nil {
		return nil, errInvalid
	}
	config, err := connconfig.Clean(rebuilt)
	if err != nil {
		return nil, userError(err.Error())
	}
	if check || !sameAddress(saved, config) {
		if err := s.CheckHost(ctx, config["Host"].(string), config["Port"].(int)); err != nil {
			return nil, userError(err.Error())
		}
	}
	if keep {
		config["Nick"] = nick
	}
	if saved, _ := saved["Pass"].(string); keepPass && saved != "" {
		config["Pass"] = saved
	}
	if channels, ok := saved["Channels"].([]any); ok {
		config["Channels"] = channels
	} else {
		config["Channels"] = []any{}
	}
	// our metadata (the avatar) is saved by liercd when the server accepts
	// it, or by Save for a disconnected network; an edit keeps it
	if md, ok := saved["Metadata"]; ok {
		config["Metadata"] = md
	} else {
		delete(config, "Metadata")
	}
	// so is a manual away (the user's /away), which liercd saves
	if away, ok := saved["Away"]; ok {
		config["Away"] = away
	} else {
		delete(config, "Away")
	}
	return config, nil
}

// sameAddress is whether two configs have the same host and port.
func sameAddress(a, b map[string]any) bool {
	addr := func(c map[string]any) string {
		return serverKey(map[string]any{"Host": c["Host"], "Port": c["Port"]})
	}
	return addr(a) == addr(b)
}

// Edit changes a connection's settings and reconnects it (Save &
// Reconnect). Everything is checked before the running connection is
// touched. liercd destroys and recreates it, even when nothing it
// connects with changed, and the row stays put meanwhile, so the
// stream always finds its owner. The row is locked from the read of the
// saved settings to the write, liercd's destroy included, so a channel
// liercd joins meanwhile (MergeConfig) lands on top instead of being
// overwritten. A missing connection is invalid.
func (s *Service) Edit(ctx context.Context, user, id string, raw []byte) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	var body []byte
	found, err := s.DB.EditConfig(ctx, id, func(stored []byte) ([]byte, error) {
		config, err := s.edited(ctx, raw, savedObject(stored), true)
		if err != nil {
			return nil, err
		}
		if body, err = respond.Marshal(config); err != nil {
			return nil, err
		}
		if err := s.destroy(ctx, id); err != nil {
			return nil, err
		}
		return body, nil
	})
	if err != nil {
		return err
	}
	if !found {
		return errInvalid
	}
	if err := s.create(ctx, id, body); err != nil {
		return err
	}
	return s.updated(ctx, user, id)
}

// destroy destroys id in liercd; one liercd doesn't have (404) is fine.
// Edits call it with the row locked, so a merge meanwhile lands on top.
func (s *Service) destroy(ctx context.Context, id string) error {
	res, err := s.liercd(ctx, id+"/destroy", nil)
	if err != nil {
		return err
	}
	if res.Status != http.StatusOK && res.Status != http.StatusNotFound {
		return userError(string(res.Body))
	}
	return nil
}

// create creates id in liercd with the config body.
func (s *Service) create(ctx context.Context, id string, body []byte) error {
	res, err := s.liercd(ctx, id+"/create", body)
	if err != nil {
		return err
	}
	if res.Status != http.StatusOK {
		return userError(string(res.Body))
	}
	return nil
}

// saveMetadata saves our metadata (the avatar) for a network that isn't
// connected: liercd refused the METADATA line (409), so the server can't
// confirm it. Only Metadata changes (an empty one removes it); then the
// connection is recreated, so liercd connects with it and sets it.
func (s *Service) saveMetadata(ctx context.Context, user, id string, v any) error {
	md, err := connconfig.CleanMetadata(v)
	if err != nil {
		return userError(err.Error())
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	var body []byte
	found, err := s.DB.EditConfig(ctx, id, func(stored []byte) ([]byte, error) {
		config, err := object(stored)
		if err != nil {
			return nil, err
		}
		if len(md) > 0 {
			config["Metadata"] = md
		} else {
			delete(config, "Metadata")
		}
		if body, err = respond.Marshal(config); err != nil {
			return nil, err
		}
		if err := s.destroy(ctx, id); err != nil {
			return nil, err
		}
		return body, nil
	})
	if err != nil {
		return err
	}
	if !found {
		return errInvalid
	}
	if err := s.create(ctx, id, body); err != nil {
		return err
	}
	return s.updated(ctx, user, id)
}

// updated reloads highlights and announces id's saved config.
func (s *Service) updated(ctx context.Context, user, id string) error {
	if err := s.NotifyHighlights(ctx); err != nil {
		return err
	}
	s.announce(ctx, user, id, "update")
	return nil
}

// Save saves a connection's settings without reconnecting it (Save):
// liercd keeps running with the ones it has, and server settings take
// effect when it next creates the connection (Save & Reconnect, or a
// liercd restart). A body with Host is the whole form, checked as Edit
// checks it, except that an unchanged address isn't checked again. One
// without is just the highlight words and alias (from a page loaded
// before Save took the whole form), and the rest of the saved config is
// kept as it is; one with Metadata is the avatar (saveMetadata).
func (s *Service) Save(ctx context.Context, user, id string, raw []byte) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	params, err := object(raw)
	if err != nil {
		return err
	}
	if md, ok := params["Metadata"]; ok {
		return s.saveMetadata(ctx, user, id, md)
	}
	if _, ok := params["Host"]; ok {
		return s.saveAll(ctx, user, id, raw)
	}
	names, err := connconfig.CleanNames(params)
	if err != nil {
		return userError(err.Error())
	}
	found, err := s.DB.EditConfig(ctx, id, func(stored []byte) ([]byte, error) {
		config, err := object(stored)
		if err != nil {
			return nil, err
		}
		delete(config, "Alias")
		for k, v := range names {
			config[k] = v
		}
		return respond.Marshal(config)
	})
	if err != nil {
		return err
	}
	if !found {
		return errInvalid
	}
	return s.updated(ctx, user, id)
}

// saveAll saves the whole form, under the row lock, without touching liercd.
func (s *Service) saveAll(ctx context.Context, user, id string, raw []byte) error {
	found, err := s.DB.EditConfig(ctx, id, func(stored []byte) ([]byte, error) {
		config, err := s.edited(ctx, raw, savedObject(stored), false)
		if err != nil {
			return nil, err
		}
		return respond.Marshal(config)
	})
	if err != nil {
		return err
	}
	if !found {
		return errInvalid
	}
	return s.updated(ctx, user, id)
}

// Delete destroys a connection in liercd and deletes its row. A connection
// liercd no longer has (404) is deleted too, so a network liercd has lost
// can still be removed.
func (s *Service) Delete(ctx context.Context, user, id string) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	res, err := s.liercd(ctx, id+"/destroy", nil)
	if err != nil {
		return err
	}
	if res.Status != http.StatusOK && res.Status != http.StatusNotFound {
		return userError(string(res.Body))
	}
	if err := s.DB.DeleteConnection(ctx, id); err != nil {
		return err
	}
	s.announce(ctx, user, id, "delete")
	return nil
}
