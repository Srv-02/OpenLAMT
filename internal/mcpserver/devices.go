package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Srv-02/openlamt/internal/amt"
	"github.com/Srv-02/openlamt/internal/favorites"
	"github.com/Srv-02/openlamt/internal/keychain"
	"github.com/Srv-02/openlamt/internal/session"
)

// FavoriteSource lists the saved favorites (*favorites.Manager).
type FavoriteSource interface {
	List() ([]favorites.Favorite, error)
}

// FavoriteEditor changes the saved favorites and their keychain entries (*favorites.Manager).
type FavoriteEditor interface {
	Add(f favorites.Favorite) error
	Update(host, username string, change func(*favorites.Favorite)) (favorites.Favorite, error)
	Delete(host, username string, deletePassword bool) error
}

// keychainError explains a store of device secrets that cannot be used: the pin file of
// certificates.pin_file, or the system keychain (on Linux: no Secret Service running).
func (s *server) keychainError(err error) error {
	var pf *pinFileError
	switch {
	case errors.As(err, &pf):
		return refuse("Cannot use the file of trusted certificates (certificates.pin_file): %v.", pf)
	case s.cfg.Certificates.PinFile && len(s.cfg.Passwords.Command) > 0:
		return refuse("The system keychain cannot be read (%v), so no password was saved or removed there. "+
			"Passwords come from passwords.command, so nothing else is needed.", err)
	case s.cfg.Certificates.PinFile:
		return refuse("Cannot read the system keychain (%v). Trusted certificates do not need it (certificates.pin_file is on), "+
			"passwords do: on a computer without a keychain, set passwords.command in the openlamt-mcp config.", err)
	}
	return refuse("Cannot read the system keychain (%v). On Linux a Secret Service provider such as gnome-keyring must be running. "+
		"On a computer without one, set certificates.pin_file (trusted certificates in a file) and passwords.command "+
		"(passwords from a program) in the openlamt-mcp config; the MCP guide explains both.", err)
}

const noTLSWarning = "The connection to this device is not encrypted (TLS is off in the favorite): " +
	"AMT traffic, including the screen and keystrokes of later KVM sessions, can be read on the network."

// openWarnings are the warnings of an open KVM or SOL session (tool "kvm" or "sol") for a
// connect call that found it open: the session keeps the TLS state it was opened with (tls), so
// a favorite whose TLS setting changed since then gets a warning instead of the stale reason (#226).
func openWarnings(warnings []string, tls bool, fav favorites.Favorite, tool string) []string {
	warnings = slices.Clone(warnings)
	switch {
	case fav.UseTLS && !tls:
		w := "The favorite now uses TLS, but this session was opened without TLS and stays unencrypted: its AMT traffic can be read on the network. " +
			"Call " + tool + "_disconnect and " + tool + "_connect to reconnect with TLS."
		if i := slices.Index(warnings, noTLSWarning); i >= 0 {
			warnings[i] = w
		} else {
			warnings = append(warnings, w)
		}
	case !fav.UseTLS && tls:
		warnings = append(warnings, "The favorite no longer uses TLS. This session was opened with TLS and stays encrypted until it ends; "+
			"the next one (after "+tool+"_disconnect, the idle timeout or a drop) opens without TLS.")
	}
	return warnings
}

// lookup finds the allowed favorite named name (its display name in the app).
func (s *server) lookup(name string) (favorites.Favorite, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return favorites.Favorite{}, refuse("device is required: give the favorite name from list_devices.")
	}
	if !s.cfg.DeviceAllowed(name) {
		return favorites.Favorite{}, refuse("Device %s is not in allowed_devices of the openlamt-mcp config.", quoteShort(name))
	}
	list, err := s.favs.List()
	if err != nil {
		return favorites.Favorite{}, fmt.Errorf("read the OpenLAMT favorites: %w", err)
	}
	var found []favorites.Favorite
	for _, f := range list {
		if f.DisplayName() == name {
			found = append(found, f)
		}
	}
	switch len(found) {
	case 0:
		return favorites.Favorite{}, refuse("No favorite named %s. Call list_devices for the names; devices are added with add_favorite or in the OpenLAMT app.", quoteShort(name))
	case 1:
		return found[0], nil
	}
	return favorites.Favorite{}, refuse("%d favorites are named %s. Give them distinct names in the OpenLAMT app.", len(found), quoteShort(name))
}

// favoritesByKey returns the allowed favorites that reach the device with key (see favKey) in
// the saved favorites as they are now: one, or more in a hand-edited file.
func (s *server) favoritesByKey(key string) ([]favorites.Favorite, error) {
	list, err := s.favs.List()
	if err != nil {
		return nil, fmt.Errorf("read the OpenLAMT favorites: %w", err)
	}
	var found []favorites.Favorite
	for _, f := range list {
		if favKey(f) == key && s.cfg.DeviceAllowed(f.DisplayName()) {
			found = append(found, f)
		}
	}
	return found, nil
}

// password finds the password of fav (see passwords.lookup); not found is a refusal.
func (s *server) password(ctx context.Context, fav favorites.Favorite) (string, error) {
	pw, _, err := s.pws.lookup(ctx, fav)
	var nf *passwordNotFoundError
	if errors.As(err, &nf) {
		return "", &refusal{msg: nf.Error()}
	}
	return pw, err
}

// favKey is what sessions, mounts and kept images are kept by: the device a favorite reaches
// (host and user), not the name the agent sent. A favorite renamed in the app keeps its session;
// one that now points to another host or user gets a new one, so input never goes to the device
// a question no longer shows.
func favKey(f favorites.Favorite) string {
	return strings.ToLower(strings.TrimSpace(f.Host)) + "\x00" + f.Username
}

// openDevice looks up the favorite and opens a session (see openFav). The caller closes the
// session.
func (s *server) openDevice(ctx context.Context, name string) (*session.Session, amt.Status, favorites.Favorite, []string, error) {
	fav, err := s.lookup(name)
	if err != nil {
		return nil, amt.Status{}, fav, nil, err
	}
	sess, st, warnings, err := s.openFav(ctx, fav)
	return sess, st, fav, warnings, err
}

// openFav opens a session to exactly the host and user of fav, the favorite a call resolved
// (and a question showed), with the password and the pinned fingerprint from the keychain or pin file. A
// TLS favorite without a pin is refused: the MCP server never pins a certificate (no
// TrustPrompt is passed). The session never switches a redirection feature on (see
// openRedirection). The caller closes the session.
func (s *server) openFav(ctx context.Context, fav favorites.Favorite) (*session.Session, amt.Status, []string, error) {
	return s.openFavEnable(ctx, fav, grantNone)
}

// grant is what a KVM, SOL or IDE-R open may switch on when it finds it off.
type grant uint8

const (
	grantNone    grant = iota // nothing: the open fails with *amt.RedirectionOffError
	grantFeature              // the feature (KVM or SOL), not the redirection port (#223)
	grantAll                  // the redirection port and the feature
)

// mayEnable is what a KVM, SOL or IDE-R open may switch on when it is off. That is a settings
// change, as with set_remote_features: nothing without the tool group settings, everything
// without require_client_confirmation, and otherwise what the person in the MCP client agreed
// to (agreed).
func (s *server) mayEnable(agreed grant) grant {
	switch {
	case !s.cfg.Enabled(GroupSettings):
		return grantNone
	case !s.cfg.RequireClientConfirmation:
		return grantAll
	}
	return agreed
}

// openRedirection is openFav for opening a KVM, SOL or IDE-R session: the feature may be
// switched on as mayEnable(agreed) says.
func (s *server) openRedirection(ctx context.Context, fav favorites.Favorite, agreed grant) (*session.Session, []string, error) {
	sess, _, warnings, err := s.openFavEnable(ctx, fav, s.mayEnable(agreed))
	return sess, warnings, err
}

// offError explains a redirection feature that is off and was not switched on; tool is the
// tool that switches it on after a question.
func (s *server) offError(err error, tool string) error {
	var off *amt.RedirectionOffError
	if !errors.As(err, &off) {
		return err
	}
	why := offAsk
	switch {
	case s.cfg.ReadOnly:
		why = offReadOnly
	case !s.cfg.Enabled(GroupSettings):
		why = offNoSettings
	}
	return &featureOffError{off: off, why: why, tool: tool}
}

// openFavEnable is openFav for a session that may switch on what enable says when a KVM, SOL
// or IDE-R open finds it off.
func (s *server) openFavEnable(ctx context.Context, fav favorites.Favorite, enable grant) (*session.Session, amt.Status, []string, error) {
	name := fav.DisplayName()
	// The consent to legacy encryption comes from the favorite only: the MCP server never gives it.
	cfg := amt.Config{Host: fav.Host, Username: fav.Username, UseTLS: fav.UseTLS, LegacyEncryption: fav.LegacyEncryption}
	var warnings []string
	if fav.UseTLS {
		fp, err := s.keys.GetFingerprint(fav.Host, fav.Username)
		switch {
		case errors.Is(err, keychain.ErrNotFound) || err == nil && strings.TrimSpace(fp) == "":
			if s.cfg.Certificates.PinFile {
				return nil, amt.Status{}, nil, refuse("The TLS certificate of %q is not trusted yet. A person runs %s in a terminal on this computer "+
					"to check and pin it; the MCP server never trusts a certificate by itself. certificates.pin_file is on, so a certificate "+
					"trusted in the OpenLAMT app does not count here.", name, commandLine("trust", name))
			}
			return nil, amt.Status{}, nil, refuse("The TLS certificate of %q is not trusted yet. A person runs %s "+
				"in a terminal on this computer, or connects once with the OpenLAMT app, to check and pin it; "+
				"the MCP server never trusts a certificate by itself.", name, commandLine("trust", name))
		case err != nil:
			return nil, amt.Status{}, nil, s.keychainError(err)
		}
		cfg.Fingerprint = fp
	} else {
		warnings = append(warnings, noTLSWarning)
	}
	pw, err := s.password(ctx, fav)
	if err != nil {
		return nil, amt.Status{}, nil, err
	}
	cfg.Password = pw
	cfg.NeverEnable = enable == grantNone
	cfg.NeverEnableListener = enable == grantFeature
	sess, st, err := session.Open(ctx, cfg, nil, s.connect)
	var le *amt.LegacyRequiredError
	if errors.As(err, &le) {
		return nil, amt.Status{}, nil, refuse("%s", legacyRefusal(name, le))
	}
	if err != nil {
		return nil, amt.Status{}, nil, err
	}
	return sess, st, warnings, nil
}

// legacyRefusal explains a device that only supports legacy encryption without the person's
// consent; name is its favorite name ("" if unknown).
func legacyRefusal(name string, le *amt.LegacyRequiredError) string {
	return fmt.Sprintf("The device only supports legacy encryption (%s): its firmware is too old for the encryption OpenLAMT uses "+
		"by default. The MCP server never allows legacy encryption by itself: a person allows it in the OpenLAMT app or runs %s "+
		"in a terminal on this computer.", le.Info.Connection(), commandLine("trust", name))
}
