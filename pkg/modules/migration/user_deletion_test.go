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

// Added by mia·nube on 2026-12-30.

package migration

import (
	"bytes"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/models"
	"code.vikunja.io/api/pkg/notifications"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeletingAUserRemovesTheirMigrations(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	notifications.Fake()
	t.Cleanup(notifications.Unfake)
	s := db.NewSession()
	defer s.Close()

	u := &user.User{Username: "importer", Email: "importer@example.com"}
	_, err := s.Insert(u)
	require.NoError(t, err)
	f, err := files.CreateWithSession(s, bytes.NewReader([]byte("upload")), "upload", 6, u)
	require.NoError(t, err)
	kept := &Status{UserID: 1, MigratorName: "todoist"}
	_, err = s.Insert(&Status{UserID: u.ID, MigratorName: "vikunja-file", ErrorMessage: "personal", UploadFileID: &f.ID}, &Status{UserID: u.ID, MigratorName: "todoist"}, kept)
	require.NoError(t, err)

	require.NoError(t, models.DeleteUser(s, u))
	require.NoError(t, s.Commit())
	t.Cleanup(func() {
		s := db.NewSession()
		defer s.Close()
		_, err := s.Where("migrator_name = ?", "todoist").Delete(&Status{})
		require.NoError(t, err)
		require.NoError(t, s.Commit())
	})

	db.AssertMissing(t, "migration_status", map[string]interface{}{"user_id": u.ID})
	db.AssertExists(t, "migration_status", map[string]interface{}{"user_id": 1, "migrator_name": "todoist"}, false)
	db.AssertMissing(t, "files", map[string]interface{}{"id": f.ID})
	_, err = files.FileStat(f)
	assert.Error(t, err, "the stored upload must be gone")
}
