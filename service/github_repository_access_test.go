package service

import (
	"core/domain"
	"core/models"
	"core/utils"
	"errors"
	"testing"

	"gorm.io/gorm"
)

// Workspace 1 owns repo 10, commit 100 and commit file 1000.
// The embedded nil interfaces make any unexpected domain call panic.
const (
	member, pending, outsider = int64(1), int64(2), int64(3)
	ws1, repo1                = int64(1), int64(10)
)

type fakeMembers struct{ domain.ManageWorkspaceDomain }

func (fakeMembers) GetByWorkspaceIdAndUser(p models.ManageWorkspace) (models.ManageWorkspace, error) {
	if p.WorkspaceID == ws1 && (p.JoinedUserID == member || p.JoinedUserID == pending) {
		p.IsAccepted = p.JoinedUserID == member
		return p, nil
	}
	return models.ManageWorkspace{}, gorm.ErrRecordNotFound
}

type fakeInstallations struct {
	domain.GitHubInstallationsDomain
}

func (fakeInstallations) GetWorkspaceIdByRepoId(id int64) (int64, error) {
	if id == repo1 {
		return ws1, nil
	}
	return 0, nil
}

func (fakeInstallations) GetWorkspaceIdByCommitId(id int64) (int64, error) {
	if id == 100 {
		return ws1, nil
	}
	return 0, nil
}

type fakeRepos struct{ domain.GitHubRepositoryDomain }

func (fakeRepos) GetRepositoryActivity(_, _ int64) ([]models.CommitActivity, error) { return nil, nil }

type fakeCommits struct{ domain.GitHubCommitsDomain }

func (fakeCommits) GetCommitDetails(int64, string) (models.CommitDetailsResponse, error) {
	return models.CommitDetailsResponse{}, nil
}

func (fakeCommits) SearchCommitsByKeyword(int64, string, int) ([]models.CommitKeywordSearchResult, error) {
	return nil, nil
}

type fakeFiles struct{ domain.GitHubCommitFilesDomain }

func (fakeFiles) GetGitHubCommitFilesByID(id int64) (models.GitHubCommitFiles, error) {
	if id == 1000 {
		return models.GitHubCommitFiles{ID: id, GithubCommitID: 100}, nil
	}
	return models.GitHubCommitFiles{}, gorm.ErrRecordNotFound
}

func (fakeFiles) GetCommitFileHistory(int64, string) ([]models.CommitFileHistory, error) {
	return nil, nil
}

type fakeEmbeddings struct {
	domain.CommitFileEmbeddingDomain
}

func (fakeEmbeddings) GetRelatedCommitFiles(string) ([]models.RelatedCommitFileResponse, error) {
	return nil, nil
}

type fakeAI struct{ domain.AiDomain }

func (fakeAI) ClassifyQueryIntent(string) (domain.ClassifiedIntent, error) {
	return domain.ClassifiedIntent{Intent: "intent:get_file_history", Filename: "main.go"}, nil
}
func (fakeAI) CallAzureChatCompletion(string, string) (string, error) { return "", nil }
func (fakeAI) QueryToWorkspace(models.WorkspaceQueryRequest, int64) (models.WorkspaceQueryResponse, error) {
	return models.WorkspaceQueryResponse{}, nil
}

func TestRepositoryAccess(t *testing.T) {
	s := &GitHubRepositoryService{
		GitHubRepositoryDomain:    fakeRepos{},
		GitHubCommitsDomain:       fakeCommits{},
		GitHubCommitFilesDomain:   fakeFiles{},
		CommitFileEmbeddingDomain: fakeEmbeddings{},
		GitHubInstallationsDomain: fakeInstallations{},
		ManageWorkspaceDomain:     fakeMembers{},
		AiDomain:                  fakeAI{},
	}
	calls := map[string]func(user int64) error{
		"activity": func(u int64) error { _, err := s.GetRepositoryActivity(u, repo1, 7); return err },
		"commit":   func(u int64) error { _, err := s.GetCommitDetails(u, repo1, "sha"); return err },
		"related":  func(u int64) error { _, err := s.GetRelatedCommitFiles(u, "1000"); return err },
		"explain": func(u int64) error {
			_, err := s.ExplainCommitFileChange(u, models.ExplainCommitFileChangeRequest{CommitFileID: "1000"})
			return err
		},
		"history": func(u int64) error { _, err := s.GetCommitFileHistory(u, repo1, "main.go"); return err },
		"search":  func(u int64) error { _, err := s.SearchCommitsByKeyword(u, ws1, "fix", 10); return err },
		"ai query": func(u int64) error {
			_, err := s.QueryToWorkspace(u, models.WorkspaceQueryRequest{}, ws1)
			return err
		},
		"old ai query": func(u int64) error {
			_, err := s.QueryWorkspace(u, models.WorkspaceQueryRequest{RepoID: repo1}, ws1)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			if err := call(member); err != nil {
				t.Errorf("member: %v", err)
			}
			for who, id := range map[string]int64{"pending invitee": pending, "outsider": outsider, "no user": 0} {
				if err := call(id); !errors.Is(err, utils.ErrAccessDenied) {
					t.Errorf("%s: got %v, want access denied", who, err)
				}
			}
		})
	}

	t.Run("unknown IDs", func(t *testing.T) {
		_, history := s.GetCommitFileHistory(member, 0, "main.go")
		_, file := s.GetRelatedCommitFiles(member, "555")
		_, foreignRepo := s.QueryWorkspace(member, models.WorkspaceQueryRequest{RepoID: 20}, ws1)
		for _, err := range []error{history, file, foreignRepo} {
			if !errors.Is(err, utils.ErrAccessDenied) {
				t.Errorf("got %v, want access denied", err)
			}
		}
	})
}
