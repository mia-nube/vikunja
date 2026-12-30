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

package webtests

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/license"
	"code.vikunja.io/api/pkg/models"
	"code.vikunja.io/api/pkg/modules/migration"
	"code.vikunja.io/api/pkg/notifications"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	userColumn  = regexp.MustCompile(`^(.*_)?(user|owner|author|notifiable)_id$|_by_id$`)
	otherColumn = regexp.MustCompile(`^(.*_)?(project|task|team|label|file|bucket|view|filter|attachment|entity|ancestor|link|comment|subject)_id$`)
)

// What a deleted user leaves on data that belongs to others: the bare number of
// a user that no longer exists. Everything else must go.
var keptUserColumns = map[string]string{
	"tasks.created_by_id":             "a task in someone else's project is shared content",
	"tasks.deleted_by_id":             "the trash of someone else's project",
	"projects.deleted_by_id":          "the trash of someone else",
	"buckets.created_by_id":           "a bucket in someone else's project is shared content",
	"task_relations.created_by_id":    "a relation between tasks of someone else",
	"files.created_by_id":             "a file only stays where someone else uses it",
	"webhooks.created_by_id":          "a webhook someone else has taken over",
	"user_invite_links.created_by_id": "an invitation belongs to the instance; upstream shows it without a creator",
}

// TestDeletingAUserCoversEveryUserReference puts one row of the user into every
// column of the registered tables that can name one. A new table is included by
// itself, and fails here until the deletion covers it.
func TestDeletingAUserCoversEveryUserReference(t *testing.T) {
	setupTestingEnv(t, "")
	t.Cleanup(func() { _ = db.LoadFixtures() })
	notifications.Fake()
	t.Cleanup(notifications.Unfake)

	names := []string{"migration"}
	seen := map[string]bool{}
	for _, bean := range slices.Concat(models.GetTables(), user.GetTables(), notifications.GetTables(), files.GetTables(), migration.GetTables(), license.GetTables()) {
		engine := db.NewSession()
		table, err := engine.Engine().TableInfo(bean)
		engine.Close()
		require.NoError(t, err)
		names = append(names, table.Name)

		userColumns := []string{}
		for _, c := range table.Columns() {
			if !strings.HasSuffix(c.Name, "_id") || !c.SQLType.IsNumeric() {
				continue
			}
			if userColumn.MatchString(c.Name) {
				userColumns = append(userColumns, c.Name)
				continue
			}
			assert.Regexp(t, otherColumn, c.Name, "%s: does this column name a user?", table.Name)
		}

		for _, name := range userColumns {
			key := table.Name + "." + name
			seen[key] = true
			t.Run(key, func(t *testing.T) {
				require.NoError(t, db.LoadFixtures())
				s := db.NewSession()
				defer s.Close()
				gone := &user.User{Username: "gone", Email: "gone@example.com"}
				other := &user.User{Username: "other", Email: "other@example.com"}
				for _, u := range []*user.User{gone, other} {
					_, err := s.Insert(u)
					require.NoError(t, err)
				}

				row := reflect.New(reflect.TypeOf(bean).Elem())
				for _, column := range userColumns {
					id := other.ID
					if column == name {
						id = gone.ID
					}
					field := row.Elem().FieldByName(table.GetColumn(column).FieldName)
					if field.Kind() == reflect.Pointer {
						field.Set(reflect.ValueOf(&id))
					} else {
						field.SetInt(id)
					}
				}
				for _, column := range table.Columns() {
					if field := row.Elem().FieldByName(column.FieldName); column.SQLType.IsJson() && field.Kind() == reflect.Pointer {
						field.Set(reflect.New(field.Type().Elem()))
					} else if column.SQLType.IsJson() && field.Kind() == reflect.Interface {
						field.Set(reflect.ValueOf("{}"))
					}
				}
				_, err := s.Insert(row.Interface())
				require.NoError(t, err)
				count := func() int64 {
					n, err := s.Table(table.Name).Where(name+" = ?", gone.ID).Count()
					require.NoError(t, err)
					return n
				}
				require.Equal(t, int64(1), count())

				require.NoError(t, models.DeleteUser(s, gone))
				if reason, kept := keptUserColumns[key]; kept {
					assert.Equal(t, int64(1), count(), reason)
				} else {
					assert.Zero(t, count(), "deleting a user leaves this row behind")
				}
			})
		}
	}
	assert.ElementsMatch(t, db.RegisteredTableNames(), names, "a package registers tables this test does not know")
	for key := range keptUserColumns {
		assert.True(t, seen[key], "%s no longer exists", key)
	}
}
