package service

import (
	"core/domain"
	"core/models"
	"core/utils"
	"errors"
	"fmt"

	"gorm.io/gorm"
)

// requireWorkspaceMember checks that the user is an accepted member of the
// workspace. Unknown workspaces also return utils.ErrAccessDenied, so callers
// cannot probe which IDs exist.
func requireWorkspaceMember(members domain.ManageWorkspaceDomain, userID, workspaceID int64) error {
	if userID == 0 || workspaceID == 0 {
		return utils.ErrAccessDenied
	}
	member, err := members.GetByWorkspaceIdAndUser(models.ManageWorkspace{
		WorkspaceID:  workspaceID,
		JoinedUserID: userID,
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return utils.ErrAccessDenied
	}
	if err != nil {
		return fmt.Errorf("failed to check workspace membership: %w", err)
	}
	if !member.IsAccepted {
		return utils.ErrAccessDenied
	}
	return nil
}
