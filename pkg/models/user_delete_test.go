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

package models

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"code.vikunja.io/api/pkg/config"
	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/events"
	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/notifications"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
	"xorm.io/xorm/schemas"
)

// Modified by mia·nube on 2026-11-17: the TestDeleteUserMiaNube* tests and
// their helpers below pin the patched deletion semantics (see the notice in
// user_delete.go); the upstream "normal" case now asserts the refusal, and
// the session and reaction cases delete a user with nothing shared.

func insertDeletionTestUser(t *testing.T, s *xorm.Session, name string) *user.User {
	t.Helper()
	u := &user.User{Username: name, Email: name + "@example.com", Status: user.StatusActive}
	_, err := s.Insert(u)
	require.NoError(t, err)
	return u
}

func insertDeletionTestFile(t *testing.T, s *xorm.Session, owner *user.User, name string) *files.File {
	t.Helper()
	content := []byte("residue " + name)
	f, err := files.CreateWithSession(s, bytes.NewReader(content), name, uint64(len(content)), owner)
	require.NoError(t, err)
	return f
}

func insertTrashedSubProject(t *testing.T, s *xorm.Session, owner *user.User, parentID int64) *Project {
	t.Helper()
	p := &Project{Title: "trashed sub-project", OwnerID: owner.ID, ParentProjectID: &parentID}
	insertTestProject(t, s, p)
	_, err := s.ID(p.ID).Delete(&Project{})
	require.NoError(t, err)
	return p
}

func assertStoredFileAbsent(t *testing.T, fileID int64) {
	t.Helper()
	db.AssertMissing(t, "files", map[string]interface{}{"id": fileID})
	_, err := files.FileStat(&files.File{ID: fileID})
	assert.True(t, os.IsNotExist(err), "stored bytes of file %d must be gone, stat error: %v", fileID, err)
}

// insertCustomisedSavedFilter creates a saved filter through the normal create
// path (which creates its views) and then customises every view: a renamed
// title, an extra bucket, a task in that bucket and a task position.
func insertCustomisedSavedFilter(t *testing.T, s *xorm.Session, owner *user.User, name string) (*SavedFilter, []*ProjectView) {
	t.Helper()
	sf := &SavedFilter{Title: "personal filter " + name, Filters: &TaskCollection{Filter: "done = false"}}
	require.NoError(t, sf.Create(s, owner))

	task := &Task{Title: "filtered task " + name, ProjectID: 1, CreatedByID: 1, Index: 9000 + owner.ID}
	_, err := s.Insert(task)
	require.NoError(t, err)

	views := []*ProjectView{}
	require.NoError(t, s.Where("project_id = ?", getProjectIDFromSavedFilterID(sf.ID)).Find(&views))
	require.NotEmpty(t, views, "creating a saved filter creates its views")
	for _, v := range views {
		_, err = s.ID(v.ID).Cols("title").Update(&ProjectView{Title: "customised " + name})
		require.NoError(t, err)
		bucket := &Bucket{Title: "custom bucket " + name, ProjectViewID: v.ID}
		_, err = s.Insert(bucket)
		require.NoError(t, err)
		_, err = s.Insert(&TaskBucket{TaskID: task.ID, BucketID: bucket.ID, ProjectViewID: v.ID})
		require.NoError(t, err)
		_, err = s.Insert(&TaskPosition{TaskID: task.ID, ProjectViewID: v.ID, Position: 42})
		require.NoError(t, err)
	}
	return sf, views
}

// deletionRefused asserts that err is the shared-resources refusal. It reads
// the message so it does not depend on the error type's name.
func deletionRefused(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err, "an unresolved shared-owner constraint must report the deletion as incomplete")
	assert.Contains(t, err.Error(), "cannot be deleted without reassigning")
}

func TestDeleteUserMiaNubeSharedData(t *testing.T) {
	t.Run("deleting a mere member never moves ownership to them and keeps the control project", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		control := insertDeletionTestUser(t, s, "control-owner")
		member := insertDeletionTestUser(t, s, "deleted-member")
		project := &Project{Title: "control project", OwnerID: control.ID}
		insertTestProject(t, s, project)
		task := &Task{Title: "control task", ProjectID: project.ID, CreatedByID: control.ID, Index: 1}
		_, err := s.Insert(task)
		require.NoError(t, err)
		_, err = s.Insert(&ProjectUser{ProjectID: project.ID, UserID: member.ID, Permission: PermissionRead})
		require.NoError(t, err)

		require.NoError(t, DeleteUser(s, member))
		require.NoError(t, s.Commit())

		db.AssertMissing(t, "users", map[string]interface{}{"id": member.ID})
		db.AssertExists(t, "projects", map[string]interface{}{"id": project.ID, "owner_id": control.ID}, false)
		db.AssertMissing(t, "projects", map[string]interface{}{"owner_id": member.ID})
		db.AssertExists(t, "tasks", map[string]interface{}{"id": task.ID, "created_by_id": control.ID}, false)
		db.AssertMissing(t, "users_projects", map[string]interface{}{"user_id": member.ID})
	})

	t.Run("an owned project others can reach refuses the deletion without reassigning it", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		owner := insertDeletionTestUser(t, s, "deleted-owner")
		other := insertDeletionTestUser(t, s, "other-member")
		project := &Project{Title: "shared owned project", OwnerID: owner.ID}
		insertTestProject(t, s, project)
		_, err := s.Insert(&ProjectUser{ProjectID: project.ID, UserID: other.ID, Permission: PermissionWrite})
		require.NoError(t, err)
		require.NoError(t, s.Commit())

		s2 := db.NewSession()
		defer s2.Close()
		deletionRefused(t, DeleteUser(s2, owner))
		require.NoError(t, s2.Rollback())

		db.AssertExists(t, "users", map[string]interface{}{"id": owner.ID}, false)
		db.AssertExists(t, "projects", map[string]interface{}{"id": project.ID, "owner_id": owner.ID}, false)
		db.AssertExists(t, "users_projects", map[string]interface{}{"project_id": project.ID, "user_id": other.ID, "permission": PermissionWrite}, false)
	})

	t.Run("the only admin of a team others remain in refuses the deletion", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		admin := insertDeletionTestUser(t, s, "deleted-team-admin")
		other := insertDeletionTestUser(t, s, "other-team-member")
		team := &Team{Name: "shared team", CreatedByID: admin.ID}
		_, err := s.Insert(team)
		require.NoError(t, err)
		_, err = s.Insert(&TeamMember{TeamID: team.ID, UserID: admin.ID, Admin: true})
		require.NoError(t, err)
		_, err = s.Insert(&TeamMember{TeamID: team.ID, UserID: other.ID, Admin: false})
		require.NoError(t, err)
		require.NoError(t, s.Commit())

		s2 := db.NewSession()
		defer s2.Close()
		deletionRefused(t, DeleteUser(s2, admin))
		require.NoError(t, s2.Rollback())

		db.AssertExists(t, "users", map[string]interface{}{"id": admin.ID}, false)
		db.AssertExists(t, "team_members", map[string]interface{}{"team_id": team.ID, "user_id": other.ID, "admin": false}, false)
	})

	t.Run("every residue category on kept data is absent after a successful deletion", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)
		s := db.NewSession()
		t.Cleanup(func() {
			events.CleanupPending(s)
			_ = s.Close()
		})
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		control := insertDeletionTestUser(t, s, "residue-control")
		gone := insertDeletionTestUser(t, s, "residue-deleted")

		project := &Project{Title: "control shared project", OwnerID: control.ID}
		insertTestProject(t, s, project)
		task := &Task{Title: "control shared task", ProjectID: project.ID, CreatedByID: control.ID, Index: 1}
		_, err := s.Insert(task)
		require.NoError(t, err)
		_, err = s.Insert(&ProjectUser{ProjectID: project.ID, UserID: gone.ID, Permission: PermissionWrite})
		require.NoError(t, err)

		comment := &TaskComment{TaskID: task.ID, AuthorID: gone.ID, Comment: "personal comment"}
		_, err = s.Insert(comment)
		require.NoError(t, err)
		_, err = s.Insert(&Reaction{UserID: control.ID, EntityID: comment.ID, EntityKind: ReactionKindComment, Value: "x"})
		require.NoError(t, err)

		attachmentFile := insertDeletionTestFile(t, s, gone, "attachment.txt")
		attachment := &TaskAttachment{TaskID: task.ID, FileID: attachmentFile.ID, CreatedByID: gone.ID}
		_, err = s.Insert(attachment)
		require.NoError(t, err)
		_, err = s.ID(task.ID).Cols("cover_image_attachment_id").Update(&Task{CoverImageAttachmentID: attachment.ID})
		require.NoError(t, err)

		label := &Label{Title: "personal label", CreatedByID: gone.ID}
		_, err = s.Insert(label)
		require.NoError(t, err)
		_, err = s.Insert(&LabelTask{TaskID: task.ID, LabelID: label.ID})
		require.NoError(t, err)

		_, err = s.Insert(&LinkSharing{Hash: "residue-link-share-hash", ProjectID: project.ID, SharedByID: gone.ID})
		require.NoError(t, err)
		_, err = s.Insert(&Webhook{TargetURL: "https://example.com/hook", Events: []string{"task.created"}, ProjectID: project.ID, CreatedByID: gone.ID})
		require.NoError(t, err)

		_, err = s.Insert(&TaskReference{TaskID: task.ID, URL: "https://example.com/personal", Title: "personal reference", CreatedByID: gone.ID})
		require.NoError(t, err)

		soloTeam := &Team{Name: "solo team", CreatedByID: gone.ID}
		_, err = s.Insert(soloTeam)
		require.NoError(t, err)
		_, err = s.Insert(&UserInviteLinkTeam{InviteLinkID: 1, TeamID: soloTeam.ID})
		require.NoError(t, err)
		_, err = s.Insert(&TeamMember{TeamID: soloTeam.ID, UserID: gone.ID, Admin: true})
		require.NoError(t, err)
		keptTeam := &Team{Name: "kept team", CreatedByID: gone.ID}
		_, err = s.Insert(keptTeam)
		require.NoError(t, err)
		_, err = s.Insert(&TeamMember{TeamID: keptTeam.ID, UserID: gone.ID, Admin: true})
		require.NoError(t, err)
		_, err = s.Insert(&TeamMember{TeamID: keptTeam.ID, UserID: control.ID, Admin: true})
		require.NoError(t, err)

		_, err = s.Insert(&Session{ID: "00000000-0000-4000-8000-0000000000aa", UserID: gone.ID, TokenHash: "residue-session-token-hash"})
		require.NoError(t, err)
		_, err = s.Insert(&user.Token{UserID: gone.ID, Token: "residue-user-token", Kind: user.TokenPasswordReset})
		require.NoError(t, err)
		_, err = s.Insert(&user.TOTP{UserID: gone.ID, Secret: "residue-totp-secret"})
		require.NoError(t, err)
		_, err = s.Insert(&OAuthCode{UserID: gone.ID, Code: "residue-oauth-code", ExpiresAt: time.Now().Add(time.Hour), ClientID: "c", RedirectURI: "r", CodeChallenge: "x", CodeChallengeMethod: "S256"})
		require.NoError(t, err)
		_, err = s.Insert(&TimeEntry{UserID: gone.ID, TaskID: task.ID, StartTime: time.Now()})
		require.NoError(t, err)
		_, err = s.Insert(&TaskUnreadStatus{TaskID: task.ID, UserID: gone.ID})
		require.NoError(t, err)
		_, err = s.Insert(&notifications.DatabaseNotification{NotifiableID: gone.ID, Notification: json.RawMessage(`{}`), Name: "residue"})
		require.NoError(t, err)

		avatar := insertDeletionTestFile(t, s, gone, "avatar.png")
		export := insertDeletionTestFile(t, s, gone, "export.zip")
		_, err = s.ID(gone.ID).Cols("avatar_file_id", "export_file_id").Update(&user.User{AvatarFileID: avatar.ID, ExportFileID: export.ID})
		require.NoError(t, err)

		require.NoError(t, DeleteUser(s, gone))
		require.NoError(t, s.Commit())
		events.DispatchPending(context.Background(), s)

		db.AssertMissing(t, "users", map[string]interface{}{"id": gone.ID})
		db.AssertMissing(t, "task_comments", map[string]interface{}{"author_id": gone.ID})
		db.AssertMissing(t, "reactions", map[string]interface{}{"entity_id": comment.ID, "entity_kind": ReactionKindComment})
		db.AssertMissing(t, "task_attachments", map[string]interface{}{"created_by_id": gone.ID})
		assertStoredFileAbsent(t, attachmentFile.ID)
		assertStoredFileAbsent(t, avatar.ID)
		assertStoredFileAbsent(t, export.ID)
		db.AssertMissing(t, "labels", map[string]interface{}{"created_by_id": gone.ID})
		db.AssertMissing(t, "label_tasks", map[string]interface{}{"label_id": label.ID})
		db.AssertMissing(t, "users_projects", map[string]interface{}{"user_id": gone.ID})
		db.AssertMissing(t, "link_shares", map[string]interface{}{"shared_by_id": gone.ID})
		db.AssertMissing(t, "webhooks", map[string]interface{}{"created_by_id": gone.ID})
		db.AssertMissing(t, "task_references", map[string]interface{}{"created_by_id": gone.ID})
		db.AssertMissing(t, "teams", map[string]interface{}{"id": soloTeam.ID})
		db.AssertMissing(t, "user_invite_link_teams", map[string]interface{}{"team_id": soloTeam.ID})
		db.AssertMissing(t, "teams", map[string]interface{}{"created_by_id": gone.ID})
		db.AssertMissing(t, "team_members", map[string]interface{}{"user_id": gone.ID})
		db.AssertMissing(t, "sessions", map[string]interface{}{"user_id": gone.ID})
		db.AssertMissing(t, "user_tokens", map[string]interface{}{"user_id": gone.ID})
		db.AssertMissing(t, "totp", map[string]interface{}{"user_id": gone.ID})
		db.AssertMissing(t, "oauth_codes", map[string]interface{}{"user_id": gone.ID})
		db.AssertMissing(t, "time_entries", map[string]interface{}{"user_id": gone.ID})
		db.AssertMissing(t, "task_unread_statuses", map[string]interface{}{"user_id": gone.ID})
		db.AssertMissing(t, "notifications", map[string]interface{}{"notifiable_id": gone.ID})

		// Unrelated owner and shared content are untouched.
		db.AssertExists(t, "projects", map[string]interface{}{"id": project.ID, "owner_id": control.ID}, false)
		db.AssertExists(t, "tasks", map[string]interface{}{"id": task.ID, "cover_image_attachment_id": 0}, false)
		db.AssertExists(t, "teams", map[string]interface{}{"id": keptTeam.ID, "created_by_id": 0}, false)
		db.AssertExists(t, "team_members", map[string]interface{}{"team_id": keptTeam.ID, "user_id": control.ID, "admin": true}, false)
		db.AssertExists(t, "users", map[string]interface{}{"id": control.ID}, false)
	})

	t.Run("saved filters go with their views and what hangs off them; another user's filter stays", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		gone := insertDeletionTestUser(t, s, "filter-deleted")
		control := insertDeletionTestUser(t, s, "filter-control")

		goneFilter, goneViews := insertCustomisedSavedFilter(t, s, gone, "deleted")
		controlFilter, controlViews := insertCustomisedSavedFilter(t, s, control, "control")

		require.NoError(t, DeleteUser(s, gone))
		require.NoError(t, s.Commit())

		db.AssertMissing(t, "saved_filters", map[string]interface{}{"id": goneFilter.ID})
		db.AssertMissing(t, "project_views", map[string]interface{}{"project_id": getProjectIDFromSavedFilterID(goneFilter.ID)})
		for _, v := range goneViews {
			for _, table := range []string{"buckets", "task_buckets", "task_positions"} {
				db.AssertMissing(t, table, map[string]interface{}{"project_view_id": v.ID})
			}
		}

		db.AssertExists(t, "saved_filters", map[string]interface{}{"id": controlFilter.ID, "owner_id": control.ID}, false)
		for _, v := range controlViews {
			db.AssertExists(t, "project_views", map[string]interface{}{"id": v.ID, "title": "customised control"}, false)
			db.AssertExists(t, "buckets", map[string]interface{}{"project_view_id": v.ID, "title": "custom bucket control"}, false)
			db.AssertExists(t, "task_buckets", map[string]interface{}{"project_view_id": v.ID}, false)
			db.AssertExists(t, "task_positions", map[string]interface{}{"project_view_id": v.ID, "position": 42}, false)
		}
	})

	t.Run("a storage-delete error fails the deletion", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		owner := insertDeletionTestUser(t, s, "storage-fault-owner")
		project := &Project{Title: "personal project", OwnerID: owner.ID}
		insertTestProject(t, s, project)
		task := &Task{Title: "personal task", ProjectID: project.ID, CreatedByID: owner.ID, Index: 1}
		_, err := s.Insert(task)
		require.NoError(t, err)
		f := insertDeletionTestFile(t, s, owner, "personal.txt")
		_, err = s.Insert(&TaskAttachment{TaskID: task.ID, FileID: f.ID, CreatedByID: owner.ID})
		require.NoError(t, err)
		require.NoError(t, s.Commit())

		files.FailRemoveForTest(t, &os.PathError{Op: "remove", Path: "attachment", Err: os.ErrPermission})

		s2 := db.NewSession()
		t.Cleanup(func() {
			events.CleanupPending(s2)
			_ = s2.Close()
		})
		err = DeleteUser(s2, owner)
		require.Error(t, err, "a failed storage delete must not be reported as an erasure")
		require.ErrorIs(t, err, os.ErrPermission)
		require.NoError(t, s2.Rollback())

		db.AssertExists(t, "users", map[string]interface{}{"id": owner.ID}, false)
		db.AssertExists(t, "files", map[string]interface{}{"id": f.ID}, false)
	})
}

func TestDeleteUser(t *testing.T) {
	t.Run("normal", func(t *testing.T) {
		// Modified by mia·nube on 2026-11-17: user 6 owns projects 6–11 that are
		// shared with other users and teams. Upstream handed them to another
		// member; the patched deletion refuses and changes nothing instead.
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := &user.User{ID: 6}
		err := DeleteUser(s, u)
		deletionRefused(t, err)
		require.True(t, IsErrUserOwnsSharedResources(err))
		var refusal *ErrUserOwnsSharedResources
		require.ErrorAs(t, err, &refusal)
		assert.Equal(t, http.StatusPreconditionFailed, refusal.HTTPError().HTTPCode)
		assert.Equal(t, ErrCodeUserOwnsSharedResources, refusal.HTTPError().Code)
		require.NoError(t, s.Rollback())
		db.AssertExists(t, "users", map[string]interface{}{"id": u.ID}, false)
		db.AssertExists(t, "projects", map[string]interface{}{"id": 24, "owner_id": u.ID}, false)
		for _, projectID := range []int64{6, 7, 8, 9, 10, 11} {
			db.AssertExists(t, "projects", map[string]interface{}{"id": projectID, "owner_id": u.ID}, false)
		}
	})
	// Modified by mia·nube on 2026-12-30: upstream runs the trash and identity
	// cases with user 6, whose shared projects refuse the deletion here, and
	// hands a shared trashed project over instead of deleting it.
	t.Run("purges the user's trashed projects", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := insertDeletionTestUser(t, s, "trash-owner")
		_, err := s.Table("projects").In("id", []int64{
			45,
			46,
		}).Update(map[string]any{"owner_id": u.ID})
		require.NoError(t, err)
		live := &Project{Title: "live project with a trashed task", OwnerID: u.ID}
		insertTestProject(t, s, live)
		fileIDs := []int64{}
		for _, projectID := range []int64{46, live.ID} {
			task := &Task{Title: "trashed task", ProjectID: projectID, CreatedByID: u.ID, Index: 900}
			_, err = s.Insert(task)
			require.NoError(t, err)
			f := insertDeletionTestFile(t, s, u, "trashed.txt")
			fileIDs = append(fileIDs, f.ID)
			_, err = s.Insert(&TaskAttachment{TaskID: task.ID, FileID: f.ID, CreatedByID: u.ID})
			require.NoError(t, err)
			_, err = s.ID(task.ID).Delete(&Task{})
			require.NoError(t, err)
		}

		events.ClearDispatchedEvents()
		require.NoError(t, DeleteUser(s, u))
		require.NoError(t, s.Commit())
		events.DispatchPending(context.Background(), s)
		for _, projectID := range []int64{45, 46, live.ID} {
			db.AssertMissing(t, "projects", map[string]interface{}{"id": projectID})
			db.AssertMissing(t, "tasks", map[string]interface{}{"project_id": projectID})
		}
		for _, id := range fileIDs {
			assertStoredFileAbsent(t, id)
		}
		doers := purgedProjectDoers(t)
		assert.Contains(t, doers, int64(45))
		assert.Contains(t, doers, int64(46))
		assert.Nil(t, doers[45], "the system purges")
	})
	t.Run("trashed projects go even if others can reach them or own a sub-project in the trash", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		// 45 is trashed, 46 below it belongs to user 1, and 47 below that to the deleted user again.
		u := insertDeletionTestUser(t, s, "shared-trash-owner")
		_, err := s.Table("projects").Where("id = ?", 45).Update(map[string]any{"owner_id": u.ID})
		require.NoError(t, err)
		_, err = s.Insert(&ProjectUser{ProjectID: 45, UserID: 4, Permission: PermissionAdmin})
		require.NoError(t, err)
		_, err = s.Insert(&TeamProject{ProjectID: 45, TeamID: 1, Permission: PermissionRead})
		require.NoError(t, err)
		nested := insertTrashedSubProject(t, s, u, 46)
		background := insertDeletionTestFile(t, s, u, "background.jpg")
		_, err = s.Table("projects").Where("id = ?", nested.ID).Update(map[string]any{"background_file_id": background.ID})
		require.NoError(t, err)

		require.NoError(t, CheckUserDeletable(s, u))
		require.NoError(t, DeleteUser(s, u))
		require.NoError(t, s.Commit())
		for _, id := range []int64{45, 46, nested.ID} {
			db.AssertMissing(t, "projects", map[string]interface{}{"id": id})
			db.AssertMissing(t, "users_projects", map[string]interface{}{"project_id": id})
			db.AssertMissing(t, "team_projects", map[string]interface{}{"project_id": id})
		}
		assertStoredFileAbsent(t, background.ID)
		db.AssertMissing(t, "users", map[string]interface{}{"id": u.ID})
		db.AssertExists(t, "users", map[string]interface{}{"id": 4}, false)
	})
	t.Run("someone else's trashed sub-project below a live project refuses the deletion", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := insertDeletionTestUser(t, s, "live-parent-owner")
		live := &Project{Title: "live", OwnerID: u.ID}
		insertTestProject(t, s, live)
		own := &Project{Title: "own, between", OwnerID: u.ID, ParentProjectID: &live.ID}
		insertTestProject(t, s, own)
		theirs := insertTrashedSubProject(t, s, &user.User{ID: 4}, own.ID)

		deletionRefused(t, CheckUserDeletable(s, u))
		deletionRefused(t, DeleteUser(s, u))
		require.NoError(t, s.Commit())
		db.AssertExists(t, "projects", map[string]interface{}{"id": theirs.ID}, false)
	})
	t.Run("a live project below a shared trashed one refuses the deletion", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := insertDeletionTestUser(t, s, "live-below-trash-owner")
		_, err := s.Table("projects").In("id", []int64{45, 46}).Update(map[string]any{"owner_id": u.ID})
		require.NoError(t, err)
		_, err = s.Table("projects").Where("id = ?", 46).Update(map[string]any{"deleted_at": nil})
		require.NoError(t, err)
		_, err = s.Insert(&ProjectUser{ProjectID: 45, UserID: 4, Permission: PermissionRead})
		require.NoError(t, err)

		deletionRefused(t, CheckUserDeletable(s, u))
		deletionRefused(t, DeleteUser(s, u))
	})
	t.Run("nobody can restore a sub-project while the deletion runs", func(t *testing.T) {
		if db.Type() != schemas.POSTGRES {
			t.Skip("SQLite has one writer")
		}
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		u := insertDeletionTestUser(t, s, "lock-owner")
		_, err := s.Table("projects").Where("id = ?", 45).Update(map[string]any{"owner_id": u.ID})
		require.NoError(t, err)
		require.NoError(t, s.Commit())

		deleting := db.NewSession()
		defer deleting.Close()
		require.NoError(t, CheckUserDeletable(deleting, u))

		restoring := db.NewSession()
		defer restoring.Close()
		_, err = restoring.Exec("SET LOCAL lock_timeout = '300ms'")
		require.NoError(t, err)
		_, err = restoring.Table("projects").Where("id = ?", 46).Update(map[string]any{"deleted_at": nil})
		require.ErrorContains(t, err, "lock timeout")
	})
	t.Run("a trashed sub-project under someone else's trashed parent goes, the parent stays", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := insertDeletionTestUser(t, s, "trash-child-owner")
		_, err := s.Table("projects").Where("id = ?", 46).Update(map[string]any{"owner_id": u.ID})
		require.NoError(t, err)

		require.NoError(t, DeleteUser(s, u))
		require.NoError(t, s.Commit())
		db.AssertMissing(t, "projects", map[string]interface{}{"id": 46})
		db.AssertExists(t, "projects", map[string]interface{}{"id": 45, "owner_id": 1}, false)
	})
	t.Run("a live shared project refuses, and the trash is untouched then", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := insertDeletionTestUser(t, s, "live-share-owner")
		_, err := s.Table("projects").In("id", []int64{45, 46}).Update(map[string]any{"owner_id": u.ID})
		require.NoError(t, err)
		live := &Project{Title: "live and shared", OwnerID: u.ID}
		insertTestProject(t, s, live)
		_, err = s.Insert(&ProjectUser{ProjectID: live.ID, UserID: 4, Permission: PermissionRead})
		require.NoError(t, err)

		deletionRefused(t, CheckUserDeletable(s, u))
		deletionRefused(t, DeleteUser(s, u))
		require.NoError(t, s.Commit())
		db.AssertExists(t, "projects", map[string]interface{}{"id": 45, "owner_id": u.ID}, false)
	})
	t.Run("someone else's live sub-project below a trashed project refuses the deletion", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := insertDeletionTestUser(t, s, "trash-parent-owner")
		_, err := s.Table("projects").Where("id = ?", 45).Update(map[string]any{"owner_id": u.ID})
		require.NoError(t, err)
		_, err = s.Table("projects").Where("id = ?", 46).Update(map[string]any{"owner_id": u.ID})
		require.NoError(t, err)
		parentID := int64(46)
		insertTestProject(t, s, &Project{Title: "live, two levels down", OwnerID: 4, ParentProjectID: &parentID})

		deletionRefused(t, CheckUserDeletable(s, u))
		deletionRefused(t, DeleteUser(s, u))
	})
	t.Run("a file a duplicated task still uses stays", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := insertDeletionTestUser(t, s, "file-sharer")
		f := insertDeletionTestFile(t, s, u, "shared.txt")
		own := &TaskAttachment{TaskID: 1, FileID: f.ID, CreatedByID: u.ID}
		_, err := s.Insert(own)
		require.NoError(t, err)
		duplicate, err := own.DuplicateTo(s, 2, &user.User{ID: 1})
		require.NoError(t, err)

		require.NoError(t, DeleteUser(s, u))
		require.NoError(t, s.Commit())
		events.DispatchPending(context.Background(), s)

		db.AssertMissing(t, "task_attachments", map[string]interface{}{"id": own.ID})
		db.AssertExists(t, "task_attachments", map[string]interface{}{"id": duplicate.ID, "file_id": f.ID}, false)
		_, err = files.FileStat(f)
		require.NoError(t, err)
	})
	t.Run("removes linked identities", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := insertDeletionTestUser(t, s, "linked")
		_, err := s.Insert(&user.Identity{UserID: u.ID, Issuer: "https://id.example.com", Subject: "linked"})
		require.NoError(t, err)

		require.NoError(t, DeleteUser(s, u))
		require.NoError(t, s.Commit())
		db.AssertMissing(t, "user_identities", map[string]interface{}{"user_id": u.ID})
		db.AssertExists(t, "user_identities", map[string]interface{}{"user_id": 1}, false)
	})
	t.Run("user with no projects", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := &user.User{ID: 4}
		err := DeleteUser(s, u)

		require.NoError(t, err)
		// No assertions for deleted projects since that user doesn't have any
	})
	t.Run("user with a default project", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := &user.User{ID: 16}
		err := DeleteUser(s, u)

		require.NoError(t, err)
		require.NoError(t, s.Commit())
		db.AssertMissing(t, "users", map[string]interface{}{"id": u.ID})
		db.AssertMissing(t, "projects", map[string]interface{}{"id": 37}) // only user16 had access to this project, and it was their default
	})
	t.Run("disabled user", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		u := &user.User{ID: 17}
		err := DeleteUser(s, u)

		require.NoError(t, err)
		require.NoError(t, s.Commit())
		db.AssertMissing(t, "users", map[string]interface{}{"id": u.ID})
	})
	t.Run("disabled user with task attachment they created", func(t *testing.T) {
		// Regression test: the cascade calls TaskAttachment.Delete -> ReadOne,
		// which loads the attachment's creator via user.GetUserByID. If the
		// creator is the disabled user being deleted, that lookup must not
		// surface ErrAccountDisabled out of the cascade.
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		project := &Project{
			Title:   "disabled user project",
			OwnerID: 17,
		}
		insertTestProject(t, s, project)

		task := &Task{
			Title:       "disabled user task",
			ProjectID:   project.ID,
			CreatedByID: 17,
			Index:       1,
		}
		_, err := s.Insert(task)
		require.NoError(t, err)

		_, err = s.Insert(&TaskAttachment{
			TaskID:      task.ID,
			FileID:      1,
			CreatedByID: 17,
		})
		require.NoError(t, err)

		err = DeleteUser(s, &user.User{ID: 17})
		require.NoError(t, err)
		require.NoError(t, s.Commit())
		db.AssertMissing(t, "users", map[string]interface{}{"id": 17})
		db.AssertMissing(t, "projects", map[string]interface{}{"id": project.ID})
		db.AssertMissing(t, "tasks", map[string]interface{}{"id": task.ID})
	})
	t.Run("cleans up task assignments and subscriptions", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		task := &Task{
			Title:       "user cleanup",
			ProjectID:   19,
			CreatedByID: 7,
			Index:       4,
		}
		_, err := s.Insert(task)
		require.NoError(t, err)

		_, err = s.Insert(&TaskAssginee{TaskID: task.ID, UserID: 4})
		require.NoError(t, err)

		_, err = s.Insert(&Subscription{EntityType: SubscriptionEntityTask, EntityID: task.ID, UserID: 4})
		require.NoError(t, err)

		_, err = s.Insert(&Subscription{EntityType: SubscriptionEntityProject, EntityID: 19, UserID: 4})
		require.NoError(t, err)

		_, err = s.Insert(&TeamMember{TeamID: 9, UserID: 4})
		require.NoError(t, err)

		err = DeleteUser(s, &user.User{ID: 4})
		require.NoError(t, err)

		require.NoError(t, s.Commit())
		db.AssertMissing(t, "task_assignees", map[string]interface{}{"user_id": 4})
		db.AssertMissing(t, "subscriptions", map[string]interface{}{"user_id": 4})
		db.AssertMissing(t, "team_members", map[string]interface{}{"user_id": 4})
	})
}

// GHSA-4hv6-xc92-j86g
// Modified by mia·nube on 2026-12-30: user 4 instead of 3 in these webhook tests,
// because user 3 owns shared projects and is refused.
func TestDeleteUser_RemovesOwnedWebhooks(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	s := db.NewSession()
	defer s.Close()
	notifications.Fake()
	t.Cleanup(notifications.Unfake)
	_, err := s.ID(1).Cols("owner_id").Update(&Webhook{OwnerID: 4})
	require.NoError(t, err)

	require.NoError(t, DeleteUser(s, &user.User{ID: 4}))
	require.NoError(t, s.Commit())

	db.AssertMissing(t, "webhooks", map[string]interface{}{"id": 1})
}

func TestDeleteUser_KeepsWebhooksCreatedForOthers(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	s := db.NewSession()
	defer s.Close()
	notifications.Fake()
	t.Cleanup(notifications.Unfake)
	_, err := s.ID(1).Cols("created_by_id").Update(&Webhook{CreatedByID: 4})
	require.NoError(t, err)

	require.NoError(t, DeleteUser(s, &user.User{ID: 4}))
	require.NoError(t, s.Commit())

	db.AssertExists(t, "webhooks", map[string]interface{}{"id": 1, "created_by_id": 4, "owner_id": 1}, false)
}

func TestDeleteUser_ListsWebhookWithDeletedCreator(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	s := db.NewSession()
	defer s.Close()
	notifications.Fake()
	t.Cleanup(notifications.Unfake)
	_, err := s.ID(1).Cols("created_by_id").Update(&Webhook{CreatedByID: 4})
	require.NoError(t, err)
	require.NoError(t, DeleteUser(s, &user.User{ID: 4}))
	require.NoError(t, s.Commit())

	owner, err := user.GetUserByID(s, 1)
	require.NoError(t, err)
	result, _, _, err := (&Webhook{ProjectID: 1}).ReadAll(s, owner, "", 1, 50)
	require.NoError(t, err)
	ws := result.([]*Webhook)
	require.Len(t, ws, 1)
	assert.Equal(t, int64(1), ws[0].ID)
	assert.Nil(t, ws[0].CreatedBy)
	assert.Equal(t, int64(1), ws[0].Owner.ID)
}

func TestDeleteUser_RevokesSessions(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	s := db.NewSession()
	defer s.Close()
	events.ClearDispatchedEvents()

	// Modified by mia·nube on 2026-11-17: fixture user 1 owns shared projects
	// and is the only admin of a shared team, so the patched deletion refuses
	// it. A user with nothing shared keeps what this test pins.
	u := insertDeletionTestUser(t, s, "session-holder")
	_, err := s.Insert(&Session{ID: "00000000-0000-4000-8000-0000000000bb", UserID: u.ID, TokenHash: "revoked-session-token-hash"})
	require.NoError(t, err)
	require.NoError(t, DeleteUser(s, u))
	assert.Zero(t, events.CountDispatchedEvents((&SessionsRevokedEvent{}).Name()))
	require.NoError(t, s.Commit())
	events.DispatchPending(context.Background(), s)

	db.AssertMissing(t, "sessions", map[string]interface{}{"user_id": u.ID})
	revoked := events.GetDispatchedEvents((&SessionsRevokedEvent{}).Name())
	require.Len(t, revoked, 1)
	require.Equal(t, &SessionsRevokedEvent{UserID: u.ID}, revoked[0])
}

func TestDeleteUser_RemovesReactions(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	s := db.NewSession()
	defer s.Close()
	notifications.Fake()
	t.Cleanup(notifications.Unfake)

	// Modified by mia·nube on 2026-11-17: see TestDeleteUser_RevokesSessions.
	u := insertDeletionTestUser(t, s, "reaction-author")
	_, err := s.Insert(&Reaction{UserID: u.ID, EntityID: 1, EntityKind: ReactionKindTask, Value: "x"})
	require.NoError(t, err)
	n, err := s.Where("user_id = ?", u.ID).Count(&Reaction{})
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	require.NoError(t, DeleteUser(s, u))
	require.NoError(t, s.Commit())

	db.AssertMissing(t, "reactions", map[string]interface{}{"user_id": u.ID})
	db.AssertExists(t, "reactions", map[string]interface{}{"user_id": 1}, false)
}

// Modified by mia·nube on 2026-12-30: upstream keeps the entries on projects and
// tasks; here every entry of the user goes. User 4 instead of 1, who is refused.
func TestDeleteUser_RemovesTimeEntries(t *testing.T) {
	db.LoadAndAssertFixtures(t)
	s := db.NewSession()
	defer s.Close()
	notifications.Fake()
	t.Cleanup(notifications.Unfake)

	start := time.Date(2018, 12, 1, 10, 0, 0, 0, time.UTC)
	own := &TimeEntry{
		UserID:    4,
		StartTime: start,
	}
	ownInProject := &TimeEntry{
		UserID:    4,
		ProjectID: 3,
		StartTime: start,
	}
	ownOnForeignTask := &TimeEntry{
		UserID:    4,
		TaskID:    32,
		StartTime: start,
	}
	other := &TimeEntry{
		UserID:    3,
		StartTime: start,
	}
	_, err := s.Insert(own, ownInProject, ownOnForeignTask, other)
	require.NoError(t, err)

	u, err := user.GetUserByID(s, 4)
	require.NoError(t, err)
	require.NoError(t, DeleteUser(s, u))
	require.NoError(t, s.Commit())

	db.AssertMissing(t, "time_entries", map[string]interface{}{"id": own.ID})
	db.AssertMissing(t, "time_entries", map[string]interface{}{"id": ownInProject.ID})
	db.AssertMissing(t, "time_entries", map[string]interface{}{"id": ownOnForeignTask.ID})
	db.AssertExists(t, "time_entries", map[string]interface{}{"id": other.ID}, false)
}

// GHSA-hq66-9qg8-jwqg
func TestDeleteUser_DoesNotPromoteSharesOnProjectsNotOwned(t *testing.T) {
	t.Run("user share", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		project := &Project{Title: "owned by user1", OwnerID: 1}
		insertTestProject(t, s, project)
		_, err := s.Insert(&ProjectUser{ProjectID: project.ID, UserID: 4, Permission: PermissionRead})
		require.NoError(t, err)

		require.NoError(t, DeleteUser(s, &user.User{ID: 4}))
		require.NoError(t, s.Commit())

		db.AssertExists(t, "projects", map[string]interface{}{"id": project.ID, "owner_id": 1}, false)
		db.AssertMissing(t, "users_projects", map[string]interface{}{"user_id": 4})
	})
	t.Run("team share", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		project := &Project{Title: "owned by user1", OwnerID: 1}
		insertTestProject(t, s, project)
		_, err := s.Insert(&TeamProject{ProjectID: project.ID, TeamID: 9, Permission: PermissionRead})
		require.NoError(t, err)
		_, err = s.Insert(&TeamMember{TeamID: 9, UserID: 4})
		require.NoError(t, err)

		require.NoError(t, DeleteUser(s, &user.User{ID: 4}))
		require.NoError(t, s.Commit())

		db.AssertExists(t, "projects", map[string]interface{}{"id": project.ID, "owner_id": 1}, false)
		db.AssertExists(t, "team_projects", map[string]interface{}{"project_id": project.ID, "team_id": 9, "permission": PermissionRead}, false)
	})
}

// GHSA-7gmh-4fw6-8xc5
func TestDeleteUser_RemovesExportAndAvatarFiles(t *testing.T) {
	setup := func(t *testing.T) (s *xorm.Session, avatar *files.File) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)
		notifications.Fake()
		t.Cleanup(notifications.Unfake)

		s = db.NewSession()
		t.Cleanup(func() {
			events.CleanupPending(s)
			_ = s.Close()
		})
		avatar, err := files.CreateWithSession(s, bytes.NewReader([]byte("avatar")), "avatar.png", 6, &user.User{ID: 4})
		require.NoError(t, err)
		_, err = s.ID(4).Cols("export_file_id", "avatar_file_id").Update(&user.User{ExportFileID: 1, AvatarFileID: avatar.ID})
		require.NoError(t, err)
		return s, avatar
	}

	t.Run("removes both", func(t *testing.T) {
		s, avatar := setup(t)

		require.NoError(t, DeleteUser(s, &user.User{ID: 4}))
		require.NoError(t, s.Commit())
		events.DispatchPending(context.Background(), s)

		db.AssertMissing(t, "files", map[string]interface{}{"id": 1})
		db.AssertMissing(t, "files", map[string]interface{}{"id": avatar.ID})
		assertBlobMissing(t, 1)
		assertBlobMissing(t, avatar.ID)
	})
	t.Run("keeps the shared default avatar", func(t *testing.T) {
		s, avatar := setup(t)
		config.DefaultSettingsAvatarFileID.Set(avatar.ID)
		t.Cleanup(func() { config.DefaultSettingsAvatarFileID.Set(0) })

		require.NoError(t, DeleteUser(s, &user.User{ID: 4}))
		require.NoError(t, s.Commit())
		events.DispatchPending(context.Background(), s)

		db.AssertExists(t, "files", map[string]interface{}{"id": avatar.ID}, false)
		_, err := files.FileStat(avatar)
		require.NoError(t, err)
	})
	t.Run("keeps files when the deletion rolls back", func(t *testing.T) {
		s, _ := setup(t)
		// Modified by mia·nube on 2026-12-30: DeleteUser removes the files as its
		// last step, so only a caller that collects them itself can still go back.
		_, stop := files.CollectRemovals(s)
		defer stop()

		require.NoError(t, DeleteUser(s, &user.User{ID: 4}))
		require.NoError(t, s.Rollback())
		events.CleanupPending(s)

		db.AssertExists(t, "files", map[string]interface{}{"id": 1}, false)
		assertBlobExists(t, 1)
	})
}

func assertBlobExists(t *testing.T, fileID int64) {
	t.Helper()
	_, err := files.FileStat(&files.File{ID: fileID})
	require.NoError(t, err)
}
