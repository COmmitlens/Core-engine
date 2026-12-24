package service

import (
	"context"
	"core/domain"
	"core/models"
	"core/queue"
	"core/utils"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/pgvector/pgvector-go"
	"gorm.io/gorm"
)

type GitHubRepositoryService struct {
	GitHubRepositoryDomain    domain.GitHubRepositoryDomain
	GitHubCommitsDomain       domain.GitHubCommitsDomain
	GitHubCommitFilesDomain   domain.GitHubCommitFilesDomain
	CommitFileEmbeddingDomain domain.CommitFileEmbeddingDomain
	GitHubInstallationsDomain domain.GitHubInstallationsDomain
	ManageWorkspaceDomain     domain.ManageWorkspaceDomain
	QueueClient               *queue.Client
	AiDomain                  domain.AiDomain
}

// authorizeWorkspace checks that the user is an accepted member of the workspace.
// Unknown workspaces also return utils.ErrAccessDenied, so callers cannot probe
// which IDs exist.
func (g *GitHubRepositoryService) authorizeWorkspace(userID, workspaceID int64) error {
	if userID == 0 || workspaceID == 0 {
		return utils.ErrAccessDenied
	}
	member, err := g.ManageWorkspaceDomain.GetByWorkspaceIdAndUser(models.ManageWorkspace{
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

func (g *GitHubRepositoryService) authorizeRepo(userID, repoID int64) error {
	workspaceID, err := g.GitHubInstallationsDomain.GetWorkspaceIdByRepoId(repoID)
	if err != nil {
		return fmt.Errorf("failed to resolve repository workspace: %w", err)
	}
	return g.authorizeWorkspace(userID, workspaceID)
}

func (g *GitHubRepositoryService) authorizeCommitFile(userID int64, commitFileID string) error {
	id, err := strconv.ParseInt(commitFileID, 10, 64)
	if err != nil {
		return utils.ErrAccessDenied
	}
	file, err := g.GitHubCommitFilesDomain.GetGitHubCommitFilesByID(id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return utils.ErrAccessDenied
	}
	if err != nil {
		return fmt.Errorf("failed to load commit file: %w", err)
	}
	workspaceID, err := g.GitHubInstallationsDomain.GetWorkspaceIdByCommitId(file.GithubCommitID)
	if err != nil {
		return fmt.Errorf("failed to resolve commit workspace: %w", err)
	}
	return g.authorizeWorkspace(userID, workspaceID)
}

// BackfillEmbeddings queues embedding tasks for every commit file that has no
// embedding yet.  Returns the number of tasks enqueued.
func (g *GitHubRepositoryService) BackfillEmbeddings() (int, error) {
	if g.QueueClient == nil {
		return 0, fmt.Errorf("queue client not configured")
	}

	files, err := g.GitHubCommitFilesDomain.GetUnembeddedCommitFiles()
	if err != nil {
		return 0, fmt.Errorf("failed to fetch unembedded files: %w", err)
	}

	enqueued := 0
	for _, f := range files {
		// Apply the same extension filter used during normal ingestion
		if !isEmbeddableFile(f.Filename) {
			continue
		}
		if err := g.QueueClient.EnqueueEmbedCommitFile(queue.EmbedCommitFilePayload{
			RepoFullName:  f.FullName,
			RepoGithubID:  f.GithubRepoID,
			RepoInstallID: f.InstallationID,
			CommitID:      f.GithubCommitID,
			CommitSHA:     "",
			CommitMessage: f.Message,
			AuthorName:    f.Author,
			FileID:        f.CommitFileID,
			Filename:      f.Filename,
			Patch:         f.Patch,
		}); err != nil {
			fmt.Printf("[backfill] failed to enqueue file_id=%d: %v\n", f.CommitFileID, err)
			continue
		}
		enqueued++
	}

	fmt.Printf("[backfill] enqueued %d / %d unembedded files\n", enqueued, len(files))
	return enqueued, nil
}

func (g *GitHubRepositoryService) GetRepositoryActivity(userID, repoID, days int64) ([]models.CommitActivity, error) {
	if err := g.authorizeRepo(userID, repoID); err != nil {
		return nil, err
	}
	data, err := g.GitHubRepositoryDomain.GetRepositoryActivity(repoID, days)
	if err != nil {
		return nil, err
	}

	return data, nil
}

func (g *GitHubRepositoryService) GetCommitDetails(userID, repoID int64, commitSHA string) (models.CommitDetailsResponse, error) {
	if err := g.authorizeRepo(userID, repoID); err != nil {
		return models.CommitDetailsResponse{}, err
	}
	data, err := g.GitHubCommitsDomain.GetCommitDetails(repoID, commitSHA)
	if err != nil {
		return models.CommitDetailsResponse{}, err
	}
	return data, nil
}

func (g *GitHubRepositoryService) GetRelatedCommitFiles(userID int64, commitFileID string) ([]models.RelatedCommitFileResponse, error) {
	if err := g.authorizeCommitFile(userID, commitFileID); err != nil {
		return nil, err
	}
	data, err := g.CommitFileEmbeddingDomain.GetRelatedCommitFiles(commitFileID)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (g *GitHubRepositoryService) ExplainCommitFileChange(userID int64, param models.ExplainCommitFileChangeRequest) (models.ExplainCommitFileChangeResponse, error) {
	if err := g.authorizeCommitFile(userID, param.CommitFileID); err != nil {
		return models.ExplainCommitFileChangeResponse{}, err
	}
	data, err := g.CommitFileEmbeddingDomain.GetRelatedCommitFiles(param.CommitFileID)
	if err != nil {
		return models.ExplainCommitFileChangeResponse{}, err
	}

	commitFileInt, err := strconv.ParseInt(param.CommitFileID, 10, 64)
	if err != nil {
		return models.ExplainCommitFileChangeResponse{}, fmt.Errorf("invalid commit file id: %w", err)
	}

	// Get the main commit file details
	mainCommitFile, err := g.GitHubCommitFilesDomain.GetGitHubCommitFilesByID(commitFileInt)
	if err != nil {
		return models.ExplainCommitFileChangeResponse{}, err
	}

	// Limit the number of related files to top 3 most similar
	maxRelatedFiles := 3
	if len(data) > maxRelatedFiles {
		data = data[:maxRelatedFiles]
	}

	// Build related files context
	relatedFilesContext, err := g.buildRelatedFilesContext(data)
	if err != nil {
		return models.ExplainCommitFileChangeResponse{}, err
	}

	// Build prompts
	systemPrompt := g.buildSystemPrompt()
	userPrompt := g.buildUserPrompt(mainCommitFile, relatedFilesContext, len(data), param.Question)

	// Log token estimation (rough: 1 token ≈ 4 chars)
	estimatedTokens := (len(systemPrompt) + len(userPrompt)) / 4
	fmt.Printf("Estimated tokens: %d\n", estimatedTokens)

	aiResponse, err := g.AiDomain.CallAzureChatCompletion(systemPrompt, userPrompt)
	if err != nil {
		return models.ExplainCommitFileChangeResponse{}, fmt.Errorf("AI service error: %w", err)
	}
	response := models.ExplainCommitFileChangeResponse{
		Summary: aiResponse,
		Reasoning: []string{
			fmt.Sprintf("Main file: %s (%s)", mainCommitFile.Filename, mainCommitFile.Status),
			fmt.Sprintf("Analyzed %d related historical changes", len(data)),
		},
		ConfidenceScore: 0.9, // Placeholder confidence score
	}

	return response, nil
}

func (g *GitHubRepositoryService) buildRelatedFilesContext(relatedFiles []models.RelatedCommitFileResponse) (string, error) {
	const (
		maxPatchChars        = 500  // Limit patch size per file
		maxTotalContextChars = 2000 // Limit total related files context
	)

	var relatedFilesContext string
	totalContextLength := 0

	for _, file := range relatedFiles {
		githubCommitFiles, err := g.GitHubCommitFilesDomain.GetGitHubCommitFilesByID(file.CommitFileID)
		if err != nil {
			continue // Skip files with errors
		}

		// Truncate patch if too long
		patch := githubCommitFiles.Patch
		if len(patch) > maxPatchChars {
			patch = patch[:maxPatchChars] + "\n... (truncated)"
		}

		fileContext := fmt.Sprintf(`
Related File %d:
- Filename: %s
- Status: %s
- Additions: %d, Deletions: %d
- Commit SHA: %s
- Author: %s
- Similarity Score: %.2f
- Patch:
%s
---
`, file.CommitFileID, githubCommitFiles.Filename, githubCommitFiles.Status,
			githubCommitFiles.Additions, githubCommitFiles.Deletions,
			file.CommitSHA, file.Author, file.Similarity, patch)

		// Check if adding this would exceed the limit
		if totalContextLength+len(fileContext) > maxTotalContextChars {
			relatedFilesContext += "\n... (additional related files omitted)"
			break
		}

		relatedFilesContext += fileContext
		totalContextLength += len(fileContext)
	}

	return relatedFilesContext, nil
}

func (g *GitHubRepositoryService) buildSystemPrompt() string {
	return `You are an expert code reviewer. Analyze commit changes and explain:
1. What changed and why
2. Major focus on user intent and reasoning behind the change, not just the surface-level diff
3. response on the basic of user main question that is asked

Be concise and technical.`
}

func (g *GitHubRepositoryService) QueryToWorkspace(userID int64, param models.WorkspaceQueryRequest, workspaceID int64) (models.WorkspaceQueryResponse, error) {
	if err := g.authorizeWorkspace(userID, workspaceID); err != nil {
		return models.WorkspaceQueryResponse{}, err
	}
	return g.queryWorkspaceAgent(param, workspaceID)
}

// queryWorkspaceAgent does no access check. Slack uses it directly because its
// workspace comes from the stored installation, not from the caller.
func (g *GitHubRepositoryService) queryWorkspaceAgent(param models.WorkspaceQueryRequest, workspaceID int64) (models.WorkspaceQueryResponse, error) {
	data, err := g.AiDomain.QueryToWorkspace(param, workspaceID)
	if err != nil {
		return models.WorkspaceQueryResponse{}, fmt.Errorf("failed to query workspace: %w", err)
	}
	return data, nil
}

func (g *GitHubRepositoryService) QueryWorkspace(userID int64, param models.WorkspaceQueryRequest, workspaceID int64) (models.WorkspaceQueryResponse, error) {
	if err := g.authorizeWorkspace(userID, workspaceID); err != nil {
		return models.WorkspaceQueryResponse{}, err
	}
	classified, err := g.AiDomain.ClassifyQueryIntent(param.Query)
	if err != nil {
		return models.WorkspaceQueryResponse{}, fmt.Errorf("failed to classify query intent: %w", err)
	}
	fmt.Printf("[intent] %s | keyword=%q author=%q filename=%q\n",
		classified.Intent, classified.Keyword, classified.Author, classified.Filename)

	switch classified.Intent {
	case "intent:code_explanation":
		return g.semantic_search(param.Query, workspaceID)
	case "intent:get_commits_by_author_and_date":
		author := classified.Author
		if author == "" {
			author = param.Author // fallback to explicit request field
		}
		from, to := resolveDateRange(param.DateRange)
		commits, _ := g.GitHubCommitsDomain.GetCommitsByAuthorAndDate(workspaceID, author, from, to)
		return g.generateCommitAnswer(param.Query, commits)
	case "intent:get_recent_commits":
		from, _ := resolveDateRange(param.DateRange)
		commits, _ := g.GitHubCommitsDomain.GetRecentCommitsByWorkspace(workspaceID, from)
		return g.generateCommitAnswer(param.Query, commits)
	case "intent:search_by_keyword":
		keyword := classified.Keyword
		if keyword == "" {
			keyword = param.Query // fallback: use full query if extraction failed
		}
		limit := param.Limit
		if limit <= 0 {
			limit = 20
		}
		results, err := g.GitHubCommitsDomain.SearchCommitsByKeyword(workspaceID, keyword, limit)
		if err != nil {
			return models.WorkspaceQueryResponse{}, fmt.Errorf("keyword search failed: %w", err)
		}
		return g.generateKeywordSearchAnswer(param.Query, keyword, results)
	case "intent:get_file_history":
		filename := classified.Filename
		if filename == "" {
			filename = param.Filename // fallback to explicit request field
		}
		if filename == "" || param.RepoID == 0 {
			return models.WorkspaceQueryResponse{
				Answer:      "Please provide a filename and repo_id to fetch file history.",
				ActionItems: []string{},
				Sources:     []models.WorkspaceQuerySource{},
			}, nil
		}
		// repo_id comes from the request body, so it needs its own check.
		if err := g.authorizeRepo(userID, param.RepoID); err != nil {
			return models.WorkspaceQueryResponse{}, err
		}
		history, err := g.GitHubCommitFilesDomain.GetCommitFileHistory(param.RepoID, filename)
		if err != nil {
			return models.WorkspaceQueryResponse{}, fmt.Errorf("file history fetch failed: %w", err)
		}
		return g.generateFileHistoryAnswer(param.Query, filename, history)
	default:
		return models.WorkspaceQueryResponse{
			Answer:      "Sorry, I can only answer questions related to code changes and commit history.",
			ActionItems: []string{},
			Sources:     []models.WorkspaceQuerySource{},
		}, nil
	}
}

func (g *GitHubRepositoryService) generateKeywordSearchAnswer(query, keyword string, results []models.CommitKeywordSearchResult) (models.WorkspaceQueryResponse, error) {
	if len(results) == 0 {
		return models.WorkspaceQueryResponse{
			Answer:      "No commits found matching that keyword.",
			ActionItems: []string{},
			Sources:     []models.WorkspaceQuerySource{},
		}, nil
	}

	var sb strings.Builder
	for i, r := range results {
		if i >= 20 {
			break
		}
		sb.WriteString(fmt.Sprintf("Commit: %s\nAuthor: %s\nDate: %s\nMessage: %s\n\n",
			r.CommitSHA, r.Author, r.CommittedAt.Format(time.RFC3339), r.Message))
	}

	systemPrompt := `You are an expert code analyst. Answer the user's question based on the provided keyword-matched commit history.
Be concise and technical.
You MUST respond with a valid JSON object (no markdown, no extra text) matching this schema:
{
  "answer": "<direct answer to the question>",
  "action_items": ["<actionable step>", ...],
  "code_patch": "",
  "impact": "<brief impact summary>"
}`
	userPrompt := fmt.Sprintf("QUESTION: %s\n\nSEARCH KEYWORD USED: %s\n\nMATCHED COMMITS:\n%s\n\nRespond ONLY with the JSON object.", query, keyword, sb.String())

	raw, err := g.AiDomain.CallAzureChatCompletion(systemPrompt, userPrompt)
	if err != nil {
		return models.WorkspaceQueryResponse{}, fmt.Errorf("LLM call failed: %w", err)
	}

	var llmResp struct {
		Answer      string   `json:"answer"`
		ActionItems []string `json:"action_items"`
		CodePatch   string   `json:"code_patch"`
		Impact      string   `json:"impact"`
	}
	if err := json.Unmarshal([]byte(raw), &llmResp); err != nil {
		llmResp.Answer = raw
	}

	var sources []models.WorkspaceQuerySource
	seen := make(map[string]bool)
	for _, r := range results {
		if len(sources) >= 3 {
			break
		}
		if seen[r.CommitSHA] {
			continue
		}
		seen[r.CommitSHA] = true
		sources = append(sources, models.WorkspaceQuerySource{
			CommitSHA: r.CommitSHA,
		})
	}

	return models.WorkspaceQueryResponse{
		Answer:      llmResp.Answer,
		ActionItems: llmResp.ActionItems,
		CodePatch:   llmResp.CodePatch,
		Impact:      llmResp.Impact,
		Sources:     sources,
	}, nil
}

func (g *GitHubRepositoryService) generateFileHistoryAnswer(query, filename string, history []models.CommitFileHistory) (models.WorkspaceQueryResponse, error) {
	if len(history) == 0 {
		return models.WorkspaceQueryResponse{
			Answer:      fmt.Sprintf("No commit history found for file: %s", filename),
			ActionItems: []string{},
			Sources:     []models.WorkspaceQuerySource{},
		}, nil
	}

	var sb strings.Builder
	for i, h := range history {
		if i >= 15 {
			break
		}
		sb.WriteString(fmt.Sprintf("Commit: %s\nAuthor: %s\nDate: %s\nStatus: %s (+%d/-%d)\nMessage: %s\n\n",
			h.CommitSHA, h.Author, h.CommittedAt.Format(time.RFC3339),
			h.Status, h.Additions, h.Deletions, h.Message))
	}

	systemPrompt := `You are an expert code analyst. Answer the user's question based on the history of changes to a specific file.
Be concise and technical.
You MUST respond with a valid JSON object (no markdown, no extra text) matching this schema:
{
  "answer": "<direct answer to the question>",
  "action_items": ["<actionable step>", ...],
  "code_patch": "",
  "impact": "<brief impact summary>"
}`
	userPrompt := fmt.Sprintf("QUESTION: %s\n\nFILE: %s\n\nCHANGE HISTORY:\n%s\n\nRespond ONLY with the JSON object.", query, filename, sb.String())

	raw, err := g.AiDomain.CallAzureChatCompletion(systemPrompt, userPrompt)
	if err != nil {
		return models.WorkspaceQueryResponse{}, fmt.Errorf("LLM call failed: %w", err)
	}

	var llmResp struct {
		Answer      string   `json:"answer"`
		ActionItems []string `json:"action_items"`
		CodePatch   string   `json:"code_patch"`
		Impact      string   `json:"impact"`
	}
	if err := json.Unmarshal([]byte(raw), &llmResp); err != nil {
		llmResp.Answer = raw
	}

	var sources []models.WorkspaceQuerySource
	seen := make(map[string]bool)
	for _, h := range history {
		if len(sources) >= 3 {
			break
		}
		if seen[h.CommitSHA] {
			continue
		}
		seen[h.CommitSHA] = true
		sources = append(sources, models.WorkspaceQuerySource{
			FileName:  filename,
			CommitSHA: h.CommitSHA,
		})
	}

	return models.WorkspaceQueryResponse{
		Answer:      llmResp.Answer,
		ActionItems: llmResp.ActionItems,
		CodePatch:   llmResp.CodePatch,
		Impact:      llmResp.Impact,
		Sources:     sources,
	}, nil
}

func (g *GitHubRepositoryService) generateCommitAnswer(query string, commits []models.GitHubCommits) (models.WorkspaceQueryResponse, error) {
	if len(commits) == 0 {
		return models.WorkspaceQueryResponse{
			Answer:      "No commits found of this user in this time period.",
			ActionItems: []string{},
			Sources:     []models.WorkspaceQuerySource{},
		}, nil
	}

	var sb strings.Builder
	for i, c := range commits {
		if i >= 20 {
			break
		}
		sb.WriteString(fmt.Sprintf("Commit: %s\nAuthor: %s\nDate: %s\nMessage: %s\n\n",
			c.CommitSHA, c.GithubAuthorName, c.CommittedAt.Format(time.RFC3339), c.CommitMessage))
	}

	systemPrompt := `You are an expert code analyst. Answer the user's question based on the provided commit history.
Be concise and technical.
You MUST respond with a valid JSON object (no markdown, no extra text) matching this schema:
{
  "answer": "<direct answer to the question>",
  "action_items": ["<actionable step>", ...],
  "code_patch": "",
  "impact": "<brief impact summary>"
}`
	userPrompt := fmt.Sprintf("QUESTION: %s\n\nCOMMIT HISTORY:\n%s\n\nRespond ONLY with the JSON object.", query, sb.String())

	raw, err := g.AiDomain.CallAzureChatCompletion(systemPrompt, userPrompt)
	if err != nil {
		return models.WorkspaceQueryResponse{}, fmt.Errorf("LLM call failed: %w", err)
	}

	var llmResp struct {
		Answer      string   `json:"answer"`
		ActionItems []string `json:"action_items"`
		CodePatch   string   `json:"code_patch"`
		Impact      string   `json:"impact"`
	}
	if err := json.Unmarshal([]byte(raw), &llmResp); err != nil {
		llmResp.Answer = raw
	}

	repoCache := make(map[int64]string)
	var sources []models.WorkspaceQuerySource
	seen := make(map[string]bool)
	for _, c := range commits {
		if len(sources) >= 3 {
			break
		}
		if seen[c.CommitSHA] {
			continue
		}
		seen[c.CommitSHA] = true
		repoName := repoCache[c.GithubRepositoryID]
		if repoName == "" {
			if repo, err := g.GitHubRepositoryDomain.GetByID(c.GithubRepositoryID); err == nil {
				repoName = repo.Name
				repoCache[c.GithubRepositoryID] = repoName
			}
		}
		sources = append(sources, models.WorkspaceQuerySource{
			CommitSHA: c.CommitSHA,
			RepoName:  repoName,
		})
	}

	return models.WorkspaceQueryResponse{
		Answer:      llmResp.Answer,
		ActionItems: llmResp.ActionItems,
		CodePatch:   llmResp.CodePatch,
		Impact:      llmResp.Impact,
		Sources:     sources,
	}, nil
}

func resolveDateRange(dateRange struct {
	StartDate time.Time `json:"start_date"`
	EndDate   time.Time `json:"end_date"`
}) (time.Time, time.Time) {
	return dateRange.StartDate, dateRange.EndDate
}

func (g *GitHubRepositoryService) semantic_search(query string, workspaceID int64) (models.WorkspaceQueryResponse, error) {
	ctx := context.Background()

	// 1. Generate query embedding
	embedding, err := GenerateEmbeddingRaw(ctx, query)
	if err != nil {
		return models.WorkspaceQueryResponse{}, fmt.Errorf("failed to generate query embedding: %w", err)
	}

	// 2. Vector similarity search scoped to workspace
	results, err := g.CommitFileEmbeddingDomain.VectorSearchByWorkspace(
		pgvector.NewVector(embedding), workspaceID, 10,
	)
	if err != nil {
		return models.WorkspaceQueryResponse{}, fmt.Errorf("vector search failed: %w", err)
	}

	if len(results) == 0 {
		return models.WorkspaceQueryResponse{
			Answer:      "No relevant code history found for this query in the workspace.",
			ActionItems: []string{},
			Sources:     []models.WorkspaceQuerySource{},
		}, nil
	}

	// 3. Build context string for LLM
	context := g.buildWorkspaceContext(results)

	// 4. Build prompts
	systemPrompt := `You are an expert code analyst. Answer the user's question based on the provided commit history context.
Be concise and technical. Reference specific files and commits when relevant.
You MUST respond with a valid JSON object (no markdown, no extra text) matching this schema:
{
  "answer": "<direct answer to the question>",
  "action_items": ["<actionable step>", ...],
  "code_patch": "<relevant unified diff or empty string>",
  "impact": "<brief impact summary>"
}`

	userPrompt := fmt.Sprintf(`Based on the following commit history from the codebase, answer this question:

QUESTION: %s

COMMIT HISTORY CONTEXT:
%s

Respond ONLY with the JSON object described in the system prompt.`, query, context)

	// 5. Call LLM
	raw, err := g.AiDomain.CallAzureChatCompletion(systemPrompt, userPrompt)
	if err != nil {
		return models.WorkspaceQueryResponse{}, fmt.Errorf("LLM call failed: %w", err)
	}

	// 6. Parse structured LLM response
	var llmResp struct {
		Answer      string   `json:"answer"`
		ActionItems []string `json:"action_items"`
		CodePatch   string   `json:"code_patch"`
		Impact      string   `json:"impact"`
	}
	if err := json.Unmarshal([]byte(raw), &llmResp); err != nil {
		// Fallback: treat raw output as plain answer
		llmResp.Answer = raw
	}

	// 7. Build sources (deduplicated by commit_file_id)
	seen := make(map[int64]bool)
	var sources []models.WorkspaceQuerySource
	for _, r := range results {
		if len(sources) >= 3 {
			break
		}
		if seen[r.CommitFileID] {
			continue
		}
		seen[r.CommitFileID] = true
		sources = append(sources, models.WorkspaceQuerySource{
			FileName:  r.Filename,
			CommitSHA: r.CommitSHA,
			RepoName:  r.RepoName,
		})
	}

	return models.WorkspaceQueryResponse{
		Answer:      llmResp.Answer,
		ActionItems: llmResp.ActionItems,
		CodePatch:   llmResp.CodePatch,
		Impact:      llmResp.Impact,
		Sources:     sources,
	}, nil
}

func (g *GitHubRepositoryService) buildWorkspaceContext(results []models.WorkspaceSearchResult) string {
	const maxPatchChars = 400
	const maxTotalChars = 3000

	var sb strings.Builder
	for i, r := range results {
		patch := r.Patch
		if len(patch) > maxPatchChars {
			patch = patch[:maxPatchChars] + "\n... (truncated)"
		}
		entry := fmt.Sprintf(`[%d] File: %s | Repo: %s | Commit: %s | Author: %s | Similarity: %.2f
Patch:
%s
---
`, i+1, r.Filename, r.RepoName, r.CommitSHA, r.Author, r.Similarity, patch)

		if sb.Len()+len(entry) > maxTotalChars {
			break
		}
		sb.WriteString(entry)
	}
	return sb.String()
}

func (g *GitHubRepositoryService) buildUserPrompt(mainCommitFile models.GitHubCommitFiles, relatedFilesContext string, relatedCount int, question string) string {
	const maxMainPatchChars = 1000

	// Truncate main file patch if too long
	mainPatch := mainCommitFile.Patch
	if len(mainPatch) > maxMainPatchChars {
		mainPatch = mainPatch[:maxMainPatchChars] + "\n... (truncated)"
	}

	return fmt.Sprintf(`Analyze this commit file change:

MAIN CHANGE:
File: %s (%s)
+%d/-%d lines
Patch:
%s

RELATED CHANGES (%d similar commits):
%s

User question: %s

Using the context above, provide a simple and direct answer to the user's question. Reference specific changes when relevant.`,
		mainCommitFile.Filename, mainCommitFile.Status,
		mainCommitFile.Additions, mainCommitFile.Deletions, mainPatch,
		relatedCount, relatedFilesContext, question)
}

func (g *GitHubRepositoryService) GetCommitFileHistory(userID, repoID int64, filename string) ([]models.CommitFileHistory, error) {
	if err := g.authorizeRepo(userID, repoID); err != nil {
		return nil, err
	}
	return g.GitHubCommitFilesDomain.GetCommitFileHistory(repoID, filename)
}

func (g *GitHubRepositoryService) SearchCommitsByKeyword(userID, workspaceID int64, keyword string, limit int) ([]models.CommitKeywordSearchResult, error) {
	if err := g.authorizeWorkspace(userID, workspaceID); err != nil {
		return nil, err
	}
	if keyword == "" {
		return nil, fmt.Errorf("keyword is required")
	}
	return g.GitHubCommitsDomain.SearchCommitsByKeyword(workspaceID, keyword, limit)
}
