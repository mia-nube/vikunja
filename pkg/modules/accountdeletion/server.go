// Vikunja is a to-do list application to facilitate your life.
// Copyright 2018-present Vikunja and contributors. All rights reserved.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

// Added by mia·nube on 2026-12-29.
//
// Package accountdeletion lets one trusted service delete the user that belongs
// to an identity of an external identity provider, when the account behind it
// is deleted there.
//
// It is a listener of its own, off unless both an address and a token are
// configured, and it can do two things only: say whether such a user exists
// and could be deleted, and delete it with models.DeleteUser, the same deletion the command line
// uses. It runs inside the server because the deletion must reach the file
// storage; a process without that storage would report files as removed that
// are still there.
//
// The caller names the identity (subject and issuers), never a user id, so a
// mistake on its side cannot select somebody else.
package accountdeletion

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"code.vikunja.io/api/pkg/config"
	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/events"
	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/log"
	"code.vikunja.io/api/pkg/models"
	"code.vikunja.io/api/pkg/user"

	"xorm.io/builder"
	"xorm.io/xorm"
)

const (
	minTokenLength = 32
	maxBodyBytes   = 4 << 10
	maxIssuers     = 10

	stateDeleted = "deleted"
	stateAbsent  = "absent"
	statePresent = "present"
)

var (
	errOtherIssuer = errors.New("a user with this subject belongs to another issuer")
	errStillThere  = errors.New("the user is still there after the deletion")
)

// identity is the external identity whose user is meant. Issuers lists every
// address the identity provider has been known by, because a user row keeps the
// one it was created with.
type identity struct {
	Subject string   `json:"subject"`
	Issuers []string `json:"issuers"`
}

func (i *identity) valid() bool {
	if strings.TrimSpace(i.Subject) == "" || len(i.Issuers) == 0 || len(i.Issuers) > maxIssuers {
		return false
	}
	for _, issuer := range i.Issuers {
		// Local and directory users have no external account to be deleted with.
		if !strings.HasPrefix(issuer, "https://") && !strings.HasPrefix(issuer, "http://") {
			return false
		}
	}
	return true
}

// NewServer returns the listener, or nil when it is not configured. A token
// that is too short is an error: it must not look like "switched off".
func NewServer() (*http.Server, error) {
	address := config.AccountDeletionInterface.GetString()
	token := config.AccountDeletionToken.GetString()
	if address == "" && token == "" {
		return nil, nil
	}
	if address == "" || len(token) < minTokenLength {
		return nil, errors.New("accountdeletion needs an interface and a token of at least 32 characters")
	}
	return &http.Server{
		Addr:              address,
		Handler:           newHandler(token),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
	}, nil
}

func newHandler(token string) http.Handler {
	want := sha256.Sum256([]byte(token))
	mux := http.NewServeMux()
	mux.HandleFunc("POST /user/lookup", handle(lookup))
	mux.HandleFunc("POST /user/delete", handle(remove))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		given, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(given))
		if !isBearer || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			reply(w, http.StatusUnauthorized, "error", "unauthorized")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func handle(action func(ctx context.Context, i *identity) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		i := &identity{}
		body := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		body.DisallowUnknownFields()
		if err := body.Decode(i); err != nil || !i.valid() {
			reply(w, http.StatusBadRequest, "error", "invalid_request")
			return
		}

		// A caller that hangs up must not stop a deletion half way through its
		// file removals.
		state, err := action(context.WithoutCancel(r.Context()), i)
		switch {
		case err == nil:
			reply(w, http.StatusOK, "state", state)
		case models.IsErrUserOwnsSharedResources(err):
			reply(w, http.StatusConflict, "error", "shared_resources")
		case user.IsErrLastAdmin(err):
			reply(w, http.StatusConflict, "error", "last_admin")
		case errors.Is(err, errOtherIssuer):
			reply(w, http.StatusConflict, "error", "other_issuer")
		default:
			log.Errorf("Account deletion failed: %s", err)
			reply(w, http.StatusInternalServerError, "error", "failed")
		}
	}
}

func reply(w http.ResponseWriter, status int, key, value string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]string{key: value}); err != nil {
		log.Debugf("Could not write the account deletion answer: %s", err)
	}
}

// find returns every user the identity can sign in as: through the columns of
// the user row, or through an identity linked to it. There can be several when
// the provider's address changed and the person signed in again afterwards.
//
// Every login of such a user must belong to the deleted account. One that does
// not (a local password, another issuer, another account of the same issuer)
// means that someone can still use this user, so deleting it would take more
// than was asked for, and "absent" would be wrong: that is errOtherIssuer, which
// needs a person to unlink one of the two.
func find(s *xorm.Session, i *identity) ([]*user.User, error) {
	linked := []*user.Identity{}
	if err := s.Where("subject = ?", i.Subject).Find(&linked); err != nil {
		return nil, err
	}
	ids := []int64{}
	for _, l := range linked {
		// Compared again here: some databases ignore case or trailing spaces.
		if l.Subject == i.Subject {
			ids = append(ids, l.UserID)
		}
	}

	rows := []*user.User{}
	if err := s.Where("subject = ?", i.Subject).Or(builder.In("id", ids)).OrderBy("id asc").Find(&rows); err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(u *user.User) bool {
		return u.Subject != i.Subject && !slices.Contains(ids, u.ID)
	})
	for _, u := range rows {
		logins, err := user.GetIdentitiesByUserID(s, u.ID)
		if err != nil {
			return nil, err
		}
		logins = append(logins, &user.Identity{Issuer: u.Issuer, Subject: u.Subject})
		for _, l := range logins {
			if l.Subject != i.Subject || !slices.Contains(i.Issuers, l.Issuer) {
				return nil, errOtherIssuer
			}
		}
	}
	return rows, nil
}

// checkAll returns the refusal of the first user that must not be deleted.
func checkAll(s *xorm.Session, users []*user.User) error {
	// Together: each of two last admins alone would still leave the other one.
	if err := user.GuardLastAdmin(s, users...); err != nil {
		return err
	}
	for _, u := range users {
		if err := models.CheckUserDeletable(s, u); err != nil {
			return err
		}
	}
	return nil
}

// lookup changes nothing. It fails with the same refusal the deletion would.
func lookup(_ context.Context, i *identity) (string, error) {
	s := db.NewSession()
	defer s.Close()

	users, err := find(s, i)
	if err != nil {
		return "", err
	}
	if err := checkAll(s, users); err != nil {
		return "", err
	}
	if len(users) == 0 {
		return stateAbsent, nil
	}
	return statePresent, nil
}

func remove(ctx context.Context, i *identity) (string, error) {
	count, err := removeAll(ctx, i)
	if err != nil {
		return "", err
	}
	if count == 0 {
		return stateAbsent, nil
	}

	// Read again in a new session: only what the database says now counts.
	state, err := lookup(ctx, i)
	if err != nil {
		return "", err
	}
	if state != stateAbsent {
		return "", errStillThere
	}
	return stateDeleted, nil
}

func removeAll(ctx context.Context, i *identity) (count int, err error) {
	s := db.NewSession()
	defer s.Close()
	defer func() {
		if err != nil {
			_ = s.Rollback()
			events.CleanupPending(s)
		}
	}()

	users, err := find(s, i)
	if err != nil {
		return 0, err
	}
	if err = checkAll(s, users); err != nil {
		return 0, err
	}
	// The stored files of all of them go last: a rollback restores the rows of
	// an already deleted user, but not the files.
	removeFiles, stop := files.CollectRemovals(s)
	defer stop()
	for _, u := range users {
		if err = models.DeleteUser(s, u); err != nil {
			return 0, err
		}
	}
	if err = removeFiles(); err != nil {
		return 0, err
	}
	if err = s.Commit(); err != nil {
		return 0, err
	}
	events.DispatchPending(ctx, s)
	return len(users), nil
}
