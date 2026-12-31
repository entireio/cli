package api

import "github.com/entireio/cli/cmd/entire/cli/trail"

// ChangeAutoMerge is whether a Change merges by itself once its blocking
// gates pass, as project trail routes return it (camelCase).
type ChangeAutoMerge struct {
	Enabled           bool                  `json:"enabled"`
	EnabledBy         *ChangeAutoMergeActor `json:"enabledBy,omitempty"`
	EnabledAt         *string               `json:"enabledAt,omitempty"`
	Source            *string               `json:"source,omitempty"`
	Available         bool                  `json:"available"`
	UnavailableReason *string               `json:"unavailableReason,omitempty"`
}

// ChangeAutoMergeActor is the account that switched auto-merge on.
type ChangeAutoMergeActor struct {
	ActorID string  `json:"actorId,omitempty"`
	Login   *string `json:"login"`
}

// TrailAutoMerge is ChangeAutoMerge as repository Change routes return it
// (snake_case, author-shaped enabled_by).
type TrailAutoMerge struct {
	Enabled           bool          `json:"enabled"`
	EnabledBy         *trail.Author `json:"enabled_by,omitempty"`
	EnabledAt         *string       `json:"enabled_at,omitempty"`
	Source            *string       `json:"source,omitempty"`
	Available         bool          `json:"available"`
	UnavailableReason *string       `json:"unavailable_reason,omitempty"`
}

// Project converts the repository shape to the project one, so callers
// render one type.
func (a *TrailAutoMerge) Project() *ChangeAutoMerge {
	if a == nil {
		return nil
	}
	out := &ChangeAutoMerge{Enabled: a.Enabled, EnabledAt: a.EnabledAt, Source: a.Source, Available: a.Available, UnavailableReason: a.UnavailableReason}
	if a.EnabledBy != nil {
		out.EnabledBy = &ChangeAutoMergeActor{ActorID: a.EnabledBy.ID, Login: a.EnabledBy.Login}
	}
	return out
}

// TrailAutoMergeUpdate switches auto-merge on a Change PATCH. ExpectedHeadSHA
// goes only with Enabled: the switch-on is refused when the Change's head is
// another commit.
type TrailAutoMergeUpdate struct {
	Enabled         bool   `json:"enabled"`
	ExpectedHeadSHA string `json:"expected_head_sha,omitempty"`
}
