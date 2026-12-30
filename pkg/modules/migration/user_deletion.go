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
	"code.vikunja.io/api/pkg/files"
	"code.vikunja.io/api/pkg/models"

	"xorm.io/builder"
	"xorm.io/xorm"
)

func init() {
	models.OnUserDeletion(deleteMigrationsOfUser)
}

// deleteMigrationsOfUser removes the migrations of a deleted user, whose error
// messages can quote their data, and an upload no import has cleaned up yet.
func deleteMigrationsOfUser(s *xorm.Session, userID int64) error {
	ofUser := builder.Or(builder.Eq{"user_id": userID}, builder.Eq{"active_user_id": userID})
	statuses := []*Status{}
	if err := s.Where(ofUser).Find(&statuses); err != nil {
		return err
	}
	for _, status := range statuses {
		if status.UploadFileID == nil {
			continue
		}
		err := (&files.File{ID: *status.UploadFileID}).DeleteOnCommit(s)
		if err != nil && !files.IsErrFileDoesNotExist(err) {
			return err
		}
	}
	_, err := s.Where(ofUser).Delete(&Status{})
	return err
}
