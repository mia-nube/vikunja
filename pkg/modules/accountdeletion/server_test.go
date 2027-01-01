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

package accountdeletion

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"code.vikunja.io/api/pkg/config"
	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/events"
	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/log"
	"code.vikunja.io/api/pkg/models"
	"code.vikunja.io/api/pkg/notifications"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm/schemas"
)

const (
	testToken = "0123456789abcdef0123456789abcdef"
	issuer    = "https://id.example.com/realms/a"
	oldIssuer = "https://old.example.com/realms/a"
	subject   = "11111111-2222-3333-4444-555555555555"
)

func TestMain(m *testing.M) {
	log.InitLogger()
	files.InitTests()
	user.InitTests()
	models.SetupTests()
	events.Fake()
	os.Exit(m.Run())
}

func setup(t *testing.T) {
	t.Helper()
	db.LoadAndAssertFixtures(t)
	notifications.Fake()
}

func insertUser(t *testing.T, name, sub, iss string) *user.User {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	u := &user.User{Username: name, Email: name + "@example.com", Status: user.StatusActive, Subject: sub, Issuer: iss}
	_, err := s.Insert(u)
	require.NoError(t, err)
	require.NoError(t, s.Commit())
	return u
}

func insertProject(t *testing.T, owner *user.User, sharedWith int64) *models.Project {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	p := &models.Project{Title: "project of " + owner.Username}
	require.NoError(t, p.Create(s, owner))
	if sharedWith != 0 {
		_, err := s.Insert(&models.ProjectUser{ProjectID: p.ID, UserID: sharedWith})
		require.NoError(t, err)
	}
	require.NoError(t, s.Commit())
	return p
}

// attach stores a file on a task in a project of the user.
func attach(t *testing.T, u *user.User, p *models.Project) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	task := &models.Task{Title: "task of " + u.Username, ProjectID: p.ID}
	require.NoError(t, task.Create(s, u))
	content := []byte("content of " + u.Username)
	f, err := files.CreateWithSession(s, bytes.NewReader(content), "a.txt", uint64(len(content)), u)
	require.NoError(t, err)
	_, err = s.Insert(&models.TaskAttachment{TaskID: task.ID, FileID: f.ID, CreatedByID: u.ID})
	require.NoError(t, err)
	require.NoError(t, s.Commit())
	return f.ID
}

func call(method, path, token, body string) (int, string) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	rec := httptest.NewRecorder()
	newHandler(testToken).ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func post(path, sub string, issuers ...string) (int, string) {
	return call(http.MethodPost, path, "Bearer "+testToken, `{"subject":"`+sub+`","issuers":["`+strings.Join(issuers, `","`)+`"]}`)
}

func fileIsStored(id int64) bool {
	_, err := files.FileStat(&files.File{ID: id})
	return err == nil
}

func TestDelete(t *testing.T) {
	setup(t)
	u := insertUser(t, "leaver", subject, issuer)
	other := insertUser(t, "stayer", "another-subject", issuer)
	fileID := attach(t, u, insertProject(t, u, 0))
	otherFile := attach(t, other, insertProject(t, other, 0))
	require.True(t, fileIsStored(fileID))

	code, body := post("/user/lookup", subject, issuer)
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `{"state":"present"}`, body)

	code, body = post("/user/delete", subject, issuer)
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `{"state":"deleted"}`, body)
	db.AssertMissing(t, "users", map[string]interface{}{"id": u.ID})
	assert.False(t, fileIsStored(fileID), "the stored bytes must be gone")
	db.AssertExists(t, "users", map[string]interface{}{"id": other.ID}, false)
	assert.True(t, fileIsStored(otherFile))

	for _, path := range []string{"/user/lookup", "/user/delete"} {
		code, body = post(path, subject, issuer)
		assert.Equal(t, http.StatusOK, code)
		assert.JSONEq(t, `{"state":"absent"}`, body)
	}
}

func TestDeleteBothRowsAfterAChangedIssuer(t *testing.T) {
	setup(t)
	first := insertUser(t, "before", subject, oldIssuer)
	second := insertUser(t, "after", subject, issuer)

	code, body := post("/user/delete", subject, issuer)
	assert.Equal(t, http.StatusConflict, code)
	assert.JSONEq(t, `{"error":"other_issuer"}`, body)
	db.AssertExists(t, "users", map[string]interface{}{"id": first.ID}, false)
	db.AssertExists(t, "users", map[string]interface{}{"id": second.ID}, false)

	code, _ = post("/user/lookup", subject, issuer)
	assert.Equal(t, http.StatusConflict, code)

	code, body = post("/user/delete", subject, issuer, oldIssuer)
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `{"state":"deleted"}`, body)
	db.AssertMissing(t, "users", map[string]interface{}{"id": first.ID})
	db.AssertMissing(t, "users", map[string]interface{}{"id": second.ID})
}

func trash(t *testing.T, p *models.Project, by *user.User) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	require.NoError(t, p.Delete(s, by))
	require.NoError(t, s.Commit())
	db.AssertExists(t, "projects", map[string]interface{}{"id": p.ID}, false)
}

func TestTrashedProjects(t *testing.T) {
	t.Run("go with their files", func(t *testing.T) {
		setup(t)
		u := insertUser(t, "tidy", subject, issuer)
		p := insertProject(t, u, 0)
		fileID := attach(t, u, p)
		trash(t, p, u)
		require.True(t, fileIsStored(fileID))

		code, body := post("/user/delete", subject, issuer)
		assert.Equal(t, http.StatusOK, code)
		assert.JSONEq(t, `{"state":"deleted"}`, body)
		db.AssertMissing(t, "projects", map[string]interface{}{"id": p.ID})
		db.AssertMissing(t, "files", map[string]interface{}{"id": fileID})
		assert.False(t, fileIsStored(fileID), "the stored bytes must be gone")
	})
	t.Run("go even if others could restore them", func(t *testing.T) {
		setup(t)
		u := insertUser(t, "sharer", subject, issuer)
		p := insertProject(t, u, 1)
		trash(t, p, u)
		code, body := post("/user/lookup", subject, issuer)
		assert.Equal(t, http.StatusOK, code)
		assert.JSONEq(t, `{"state":"present"}`, body)
		code, body = post("/user/delete", subject, issuer)
		assert.Equal(t, http.StatusOK, code)
		assert.JSONEq(t, `{"state":"deleted"}`, body)
		db.AssertMissing(t, "projects", map[string]interface{}{"id": p.ID})
		db.AssertMissing(t, "users", map[string]interface{}{"id": u.ID})
	})
}

func linkIdentity(t *testing.T, u *user.User, sub, iss string) {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	_, err := s.Insert(&user.Identity{UserID: u.ID, Issuer: iss, Subject: sub})
	require.NoError(t, err)
	require.NoError(t, s.Commit())
}

func TestLinkedIdentities(t *testing.T) {
	refused := func(t *testing.T, u *user.User) {
		t.Helper()
		for _, path := range []string{"/user/lookup", "/user/delete"} {
			code, body := post(path, subject, issuer)
			assert.Equal(t, http.StatusConflict, code, path)
			assert.JSONEq(t, `{"error":"other_issuer"}`, body, path)
		}
		db.AssertExists(t, "users", map[string]interface{}{"id": u.ID}, false)
	}
	t.Run("every login belongs to the deleted account", func(t *testing.T) {
		setup(t)
		u := insertUser(t, "moved", subject, oldIssuer)
		linkIdentity(t, u, subject, issuer)
		code, body := post("/user/lookup", subject, issuer, oldIssuer)
		assert.Equal(t, http.StatusOK, code)
		assert.JSONEq(t, `{"state":"present"}`, body)
		code, body = post("/user/delete", subject, issuer, oldIssuer)
		assert.Equal(t, http.StatusOK, code)
		assert.JSONEq(t, `{"state":"deleted"}`, body)
		db.AssertMissing(t, "users", map[string]interface{}{"id": u.ID})
		db.AssertMissing(t, "user_identities", map[string]interface{}{"user_id": u.ID})
	})
	t.Run("linked to a local user", func(t *testing.T) {
		setup(t)
		u := insertUser(t, "local", "", user.IssuerLocal)
		linkIdentity(t, u, subject, issuer)
		refused(t, u)
	})
	t.Run("linked to the user of another account", func(t *testing.T) {
		setup(t)
		u := insertUser(t, "two-accounts", "another-subject", issuer)
		linkIdentity(t, u, subject, oldIssuer)
		refused(t, u)
	})
	t.Run("the user also signs in through another issuer", func(t *testing.T) {
		setup(t)
		u := insertUser(t, "two-logins", subject, issuer)
		linkIdentity(t, u, "another-subject", "https://other.example.com")
		refused(t, u)
	})
	t.Run("the identity of someone else does not matter", func(t *testing.T) {
		setup(t)
		other := insertUser(t, "someone", "", user.IssuerLocal)
		linkIdentity(t, other, strings.ToUpper(subject)+"x", issuer)
		code, body := post("/user/delete", subject, issuer)
		assert.Equal(t, http.StatusOK, code)
		assert.JSONEq(t, `{"state":"absent"}`, body)
	})
}

func TestRefusalsChangeNothing(t *testing.T) {
	t.Run("a project others use", func(t *testing.T) {
		setup(t)
		u := insertUser(t, "owner", subject, issuer)
		p := insertProject(t, u, 1)
		for _, path := range []string{"/user/lookup", "/user/delete"} {
			code, body := post(path, subject, issuer)
			assert.Equal(t, http.StatusConflict, code, path)
			assert.JSONEq(t, `{"error":"shared_resources"}`, body, path)
		}
		db.AssertExists(t, "users", map[string]interface{}{"id": u.ID}, false)
		db.AssertExists(t, "projects", map[string]interface{}{"id": p.ID, "owner_id": u.ID}, false)
	})
	t.Run("the storage refuses to remove a file", func(t *testing.T) {
		setup(t)
		u := insertUser(t, "stuck", subject, issuer)
		p := insertProject(t, u, 0)
		fileID := attach(t, u, p)
		files.FailRemoveForTest(t, errors.New("read-only"))
		code, body := post("/user/delete", subject, issuer)
		assert.Equal(t, http.StatusInternalServerError, code)
		assert.JSONEq(t, `{"error":"failed"}`, body)
		db.AssertExists(t, "users", map[string]interface{}{"id": u.ID}, false)
		// The rows removed before the failure are back, so a retry finds the file again.
		db.AssertExists(t, "files", map[string]interface{}{"id": fileID}, false)
		db.AssertExists(t, "projects", map[string]interface{}{"id": p.ID}, false)
		db.AssertExists(t, "task_attachments", map[string]interface{}{"file_id": fileID}, false)
	})
}

func TestAProfileFileThatStaysIsNotDeleted(t *testing.T) {
	for _, column := range []string{"export_file_id", "avatar_file_id"} {
		t.Run(column, func(t *testing.T) {
			setup(t)
			u := insertUser(t, "stuck", subject, issuer)
			s := db.NewSession()
			defer s.Close()
			f, err := files.CreateWithSession(s, bytes.NewReader([]byte("mine")), "mine", 4, u)
			require.NoError(t, err)
			_, err = s.Table("users").Where("id = ?", u.ID).Update(map[string]interface{}{column: f.ID})
			require.NoError(t, err)
			require.NoError(t, s.Commit())
			files.FailRemoveForTest(t, errors.New("read-only"))

			code, body := post("/user/delete", subject, issuer)
			assert.Equal(t, http.StatusInternalServerError, code)
			assert.JSONEq(t, `{"error":"failed"}`, body)
			db.AssertExists(t, "users", map[string]interface{}{"id": u.ID, column: f.ID}, false)
			db.AssertExists(t, "files", map[string]interface{}{"id": f.ID}, false)
		})
	}
}

func TestTheOnlyAdminsRefuseTogether(t *testing.T) {
	setup(t)
	first, second := insertUser(t, "before", subject, oldIssuer), insertUser(t, "after", subject, issuer)
	fileID := attach(t, first, insertProject(t, first, 0))
	s := db.NewSession()
	defer s.Close()
	_, err := s.Table("users").Where("id > 0").Update(map[string]interface{}{"is_admin": false})
	require.NoError(t, err)
	_, err = s.Table("users").In("id", first.ID, second.ID).Update(map[string]interface{}{"is_admin": true})
	require.NoError(t, err)
	require.NoError(t, s.Commit())

	for _, path := range []string{"/user/lookup", "/user/delete"} {
		code, body := post(path, subject, issuer, oldIssuer)
		assert.Equal(t, http.StatusConflict, code, path)
		assert.JSONEq(t, `{"error":"last_admin"}`, body, path)
	}
	db.AssertExists(t, "users", map[string]interface{}{"id": first.ID}, false)
	assert.True(t, fileIsStored(fileID), "the stored bytes must still be there")
}

func TestALaterErrorKeepsTheFilesOfTheFirst(t *testing.T) {
	if db.Type() != schemas.SQLITE {
		t.Skip("the trigger is written for SQLite")
	}
	setup(t)
	first, second := insertUser(t, "before", subject, oldIssuer), insertUser(t, "after", subject, issuer)
	fileID := attach(t, first, insertProject(t, first, 0))
	exec := func(query string) {
		s := db.NewSession()
		defer s.Close()
		_, err := s.Exec(query)
		require.NoError(t, err)
		require.NoError(t, s.Commit())
	}
	exec("CREATE TRIGGER keep_user BEFORE DELETE ON users WHEN OLD.username = 'after' BEGIN SELECT RAISE(ABORT, 'kept'); END")
	t.Cleanup(func() { exec("DROP TRIGGER keep_user") })

	code, _ := post("/user/delete", subject, issuer, oldIssuer)
	assert.Equal(t, http.StatusInternalServerError, code)
	db.AssertExists(t, "users", map[string]interface{}{"id": first.ID}, false)
	db.AssertExists(t, "users", map[string]interface{}{"id": second.ID}, false)
	db.AssertExists(t, "files", map[string]interface{}{"id": fileID}, false)
	assert.True(t, fileIsStored(fileID), "the stored bytes must still be there")
}

// Stored bytes do not come back with a rollback, so a refusal for a later user
// must be found before the first one is touched.
func TestALaterRefusalKeepsTheFilesOfTheFirst(t *testing.T) {
	check := func(t *testing.T, first, second *user.User) {
		t.Helper()
		fileID := attach(t, first, insertProject(t, first, 0))
		insertProject(t, second, 1)
		require.True(t, fileIsStored(fileID))

		code, body := post("/user/delete", subject, issuer, oldIssuer)
		assert.Equal(t, http.StatusConflict, code)
		assert.JSONEq(t, `{"error":"shared_resources"}`, body)
		assert.True(t, fileIsStored(fileID), "the stored bytes must still be there")
		db.AssertExists(t, "users", map[string]interface{}{"id": first.ID}, false)
		db.AssertExists(t, "users", map[string]interface{}{"id": second.ID}, false)
	}
	t.Run("two rows of one identity", func(t *testing.T) {
		setup(t)
		check(t, insertUser(t, "before", subject, oldIssuer), insertUser(t, "after", subject, issuer))
	})
	t.Run("two bots of one user", func(t *testing.T) {
		setup(t)
		owner := insertUser(t, "botowner", subject, issuer)
		bots := []*user.User{insertUser(t, "bot-one", "", user.IssuerLocal), insertUser(t, "bot-two", "", user.IssuerLocal)}
		s := db.NewSession()
		defer s.Close()
		for _, bot := range bots {
			_, err := s.Table("users").Where("id = ?", bot.ID).Update(map[string]interface{}{"bot_owner_id": owner.ID})
			require.NoError(t, err)
		}
		require.NoError(t, s.Commit())
		check(t, bots[0], bots[1])
	})
}

func TestNobodyGetsInWithoutTheToken(t *testing.T) {
	setup(t)
	u := insertUser(t, "guarded", subject, issuer)
	body := `{"subject":"` + subject + `","issuers":["` + issuer + `"]}`
	for _, token := range []string{"", testToken, "Bearer ", "Bearer wrong", "Bearer " + testToken + "x", "Basic " + testToken} {
		code, _ := call(http.MethodPost, "/user/delete", token, body)
		assert.Equal(t, http.StatusUnauthorized, code, "token %q", token)
	}
	db.AssertExists(t, "users", map[string]interface{}{"id": u.ID}, false)
}

func TestInvalidRequests(t *testing.T) {
	setup(t)
	for _, body := range []string{
		``, `{}`, `{"subject":"a"}`, `{"subject":" ","issuers":["` + issuer + `"]}`, `{"subject":"a","issuers":[]}`,
		`{"subject":"a","issuers":["local"]}`, `{"subject":"a","issuers":[""]}`, `{"subject":"a","issuers":["` + issuer + `"],"id":1}`,
		`{"subject":"` + strings.Repeat("a", maxBodyBytes) + `","issuers":["` + issuer + `"]}`,
	} {
		code, _ := call(http.MethodPost, "/user/delete", "Bearer "+testToken, body)
		assert.Equal(t, http.StatusBadRequest, code, "body %.60q", body)
	}
	code, _ := call(http.MethodGet, "/user/delete", "Bearer "+testToken, "")
	assert.Equal(t, http.StatusMethodNotAllowed, code)
	code, _ = call(http.MethodPost, "/users", "Bearer "+testToken, "{}")
	assert.Equal(t, http.StatusNotFound, code)
}

func TestConfiguration(t *testing.T) {
	set := func(address, token string) {
		config.AccountDeletionInterface.Set(address)
		config.AccountDeletionToken.Set(token)
	}
	t.Cleanup(func() { set("", "") })

	set("", "")
	server, err := NewServer()
	require.NoError(t, err)
	assert.Nil(t, server, "off unless configured")

	for _, c := range [][2]string{{":3457", ""}, {":3457", "short"}, {"", testToken}} {
		set(c[0], c[1])
		_, err = NewServer()
		require.Error(t, err, "%v", c)
	}

	set(":3457", testToken)
	server, err = NewServer()
	require.NoError(t, err)
	assert.Equal(t, ":3457", server.Addr)
}
