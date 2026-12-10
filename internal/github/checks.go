package github

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
)

// CheckRun is the part of GitHub's response the platform keeps.
type CheckRun struct {
	ID int64 `json:"id"`
}

// CheckOutput is the short text shown under a check run.
type CheckOutput struct {
	Title   string `json:"title,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// CheckRunRequest creates a check run. Status is queued, in_progress or completed; Conclusion
// is required when Status is completed.
type CheckRunRequest struct {
	Name        string      `json:"name"`
	HeadSHA     string      `json:"head_sha"`
	Status      string      `json:"status"`
	Conclusion  string      `json:"conclusion,omitempty"`
	ExternalID  string      `json:"external_id,omitempty"`
	DetailsURL  string      `json:"details_url,omitempty"`
	StartedAt   string      `json:"started_at,omitempty"`
	CompletedAt string      `json:"completed_at,omitempty"`
	Output      CheckOutput `json:"output"`
}

// CheckRunUpdate completes or advances an existing check run.
type CheckRunUpdate struct {
	Status      string      `json:"status"`
	Conclusion  string      `json:"conclusion,omitempty"`
	CompletedAt string      `json:"completed_at,omitempty"`
	Output      CheckOutput `json:"output"`
}

// CreateCheckRun posts a check run on a commit.
func CreateCheckRun(ctx context.Context, token, fullName string, req CheckRunRequest) (CheckRun, error) {
	path, err := repoPath(fullName)
	if err != nil {
		return CheckRun{}, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return CheckRun{}, err
	}
	var out CheckRun
	if err := doJSON(ctx, http.MethodPost, APIBase+"/repos/"+path+"/check-runs", token, bytes.NewReader(body), &out); err != nil {
		return out, err
	}
	return out, nil
}

// FindCheckRunByExternalID looks for an existing check run on a commit carrying our
// external ID, so a lost local save doesn't create a duplicate. Pages are bounded.
func FindCheckRunByExternalID(ctx context.Context, token, fullName, headSHA, externalID string) (int64, bool, error) {
	path, err := repoPath(fullName)
	if err != nil {
		return 0, false, err
	}
	for page := 1; page <= 5; page++ {
		var res struct {
			CheckRuns []struct {
				ID         int64  `json:"id"`
				ExternalID string `json:"external_id"`
			} `json:"check_runs"`
		}
		target := APIBase + "/repos/" + path + "/commits/" + headSHA + "/check-runs?per_page=100&page=" + strconv.Itoa(page)
		if err := doJSON(ctx, "GET", target, token, nil, &res); err != nil {
			return 0, false, err
		}
		for _, run := range res.CheckRuns {
			if run.ExternalID == externalID {
				return run.ID, true, nil
			}
		}
		if len(res.CheckRuns) < 100 {
			break
		}
	}
	return 0, false, nil
}

// UpdateCheckRun patches an existing check run.
func UpdateCheckRun(ctx context.Context, token, fullName string, id int64, req CheckRunUpdate) error {
	path, err := repoPath(fullName)
	if err != nil {
		return err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return doJSON(ctx, http.MethodPatch, APIBase+"/repos/"+path+"/check-runs/"+strconv.FormatInt(id, 10), token, bytes.NewReader(body), nil)
}
