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
	"io"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
)

func TestTaskDuplicate(t *testing.T) {
	t.Run("basic duplicate", func(t *testing.T) {
		files.InitTestFileFixtures(t)
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		u := &user.User{ID: 1}

		td := &TaskDuplicate{
			TaskID: 1,
		}
		can, err := td.CanCreate(s, u)
		require.NoError(t, err)
		assert.True(t, can)
		err = td.Create(s, u)
		require.NoError(t, err)
		assert.NotEqual(t, int64(0), td.Task.ID)
		assert.NotEqual(t, int64(1), td.Task.ID)
		assert.Equal(t, "task #1", td.Task.Title)

		// Verify labels were copied
		labelCount, err := s.Where("task_id = ?", td.Task.ID).Count(&LabelTask{})
		require.NoError(t, err)
		originalLabelCount, err := s.Where("task_id = ?", int64(1)).Count(&LabelTask{})
		require.NoError(t, err)
		assert.Equal(t, originalLabelCount, labelCount)

		// Verify assignees were copied
		assigneeCount, err := s.Where("task_id = ?", td.Task.ID).Count(&TaskAssginee{})
		require.NoError(t, err)
		originalAssigneeCount, err := s.Where("task_id = ?", int64(1)).Count(&TaskAssginee{})
		require.NoError(t, err)
		assert.Equal(t, originalAssigneeCount, assigneeCount)

		// Verify a "copiedfrom" relation was created
		relationCount, err := s.
			Where("task_id = ? AND other_task_id = ? AND relation_kind = ?",
				td.Task.ID, int64(1), RelationKindCopiedFrom).
			Count(&TaskRelation{})
		require.NoError(t, err)
		assert.Equal(t, int64(1), relationCount)
	})

	t.Run("attachment content is shared", func(t *testing.T) {
		files.InitTestFileFixtures(t)
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		u := &user.User{ID: 1}
		_, err := s.ID(1).Cols("cover_image_attachment_id").Update(&Task{CoverImageAttachmentID: 1})
		require.NoError(t, err)
		td := &TaskDuplicate{TaskID: 1}
		require.NoError(t, td.Create(s, u))

		attachments := []*TaskAttachment{}
		require.NoError(t, s.Where("task_id = ?", td.Task.ID).Find(&attachments))
		require.Len(t, attachments, 2)
		assert.Contains(t, []int64{attachments[0].ID, attachments[1].ID}, td.Task.CoverImageAttachmentID)
		assert.NotEqual(t, int64(1), td.Task.CoverImageAttachmentID)
		for _, attachment := range attachments {
			assert.Equal(t, int64(1), attachment.FileID)
			file := &files.File{ID: attachment.FileID}
			require.NoError(t, file.LoadFileMetaByID(s))
			require.NoError(t, file.LoadFileByID())
			content, err := io.ReadAll(file.File)
			require.NoError(t, err)
			require.NoError(t, file.File.Close())
			assert.Equal(t, "testfile1", string(content))
		}
	})

	t.Run("no permission", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		// User 2 does not have write access to task 1's project (project 1)
		u := &user.User{ID: 2}

		td := &TaskDuplicate{
			TaskID: 1,
		}
		can, err := td.CanCreate(s, u)
		require.NoError(t, err)
		assert.False(t, can)
	})

	t.Run("archived project", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()

		// Task 35 lives in project 21 which is archived through its parent project 22
		td := &TaskDuplicate{
			TaskID: 35,
		}
		_, err := td.CanCreate(s, &user.User{ID: 1})
		assert.True(t, IsErrProjectIsArchived(err))
	})
}

// Added by mia·nube on 2026-12-30.
func TestDuplicatesKeepLinkAttachments(t *testing.T) {
	link := func(t *testing.T, s *xorm.Session) *TaskAttachment {
		t.Helper()
		ta := &TaskAttachment{TaskID: 1, LinkProvider: "testdrive", LinkRef: "ref-1", LinkName: "plan.pdf", LinkSize: 42, LinkMime: "application/pdf", CreatedByID: 1}
		_, err := s.Insert(ta)
		require.NoError(t, err)
		return ta
	}
	assertCopied := func(t *testing.T, s *xorm.Session, taskID int64) {
		t.Helper()
		got := []*TaskAttachment{}
		require.NoError(t, s.Where("task_id = ? AND link_provider = ?", taskID, "testdrive").Find(&got))
		require.Len(t, got, 1)
		assert.Equal(t, "ref-1", got[0].LinkRef)
		assert.Equal(t, "plan.pdf", got[0].LinkName)
		assert.Equal(t, int64(42), got[0].LinkSize)
		assert.Equal(t, "application/pdf", got[0].LinkMime)
		assert.Zero(t, got[0].FileID)
	}
	u := &user.User{ID: 1}

	t.Run("task", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)
		s := db.NewSession()
		defer s.Close()
		link(t, s)
		td := &TaskDuplicate{TaskID: 1}
		require.NoError(t, td.Create(s, u))
		assertCopied(t, s, td.Task.ID)
	})
	t.Run("project", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		files.InitTestFileFixtures(t)
		s := db.NewSession()
		defer s.Close()
		link(t, s)
		pd := &ProjectDuplicate{ProjectID: 1}
		can, err := pd.CanCreate(s, u)
		require.NoError(t, err)
		require.True(t, can)
		require.NoError(t, pd.Create(s, u))
		original, copied := &Task{}, &Task{}
		_, err = s.ID(1).Get(original)
		require.NoError(t, err)
		has, err := s.Where("project_id = ? AND title = ?", pd.Project.ID, original.Title).Get(copied)
		require.NoError(t, err)
		require.True(t, has)
		assertCopied(t, s, copied.ID)
	})
	t.Run("deleting a link touches no file", func(t *testing.T) {
		db.LoadAndAssertFixtures(t)
		s := db.NewSession()
		defer s.Close()
		ta := link(t, s)
		before, err := s.Count(&files.File{})
		require.NoError(t, err)
		require.NoError(t, (&TaskAttachment{ID: ta.ID, TaskID: 1}).Delete(s, u))
		after, err := s.Count(&files.File{})
		require.NoError(t, err)
		assert.Equal(t, before, after)
		has, err := s.ID(ta.ID).Exist(&TaskAttachment{})
		require.NoError(t, err)
		assert.False(t, has)
	})
}
