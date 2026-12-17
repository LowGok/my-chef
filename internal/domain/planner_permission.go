package domain

import "time"

type PlannerSharedFields struct {
	Dates       []string                 `json:"dates"`
	Adults      int                      `json:"adults"`
	Children    int                      `json:"children"`
	MaxMinutes  int                      `json:"maxMinutes"`
	Budget      string                   `json:"budget"`
	Region      string                   `json:"region"`
	Creativity  int                      `json:"creativity"`
	CurrentDate string                   `json:"currentDate"`
	Preferences PlannerSharedPreferences `json:"preferences"`
}

type PlannerSharedPreferences struct {
	Diet      []string `json:"diet"`
	Allergens []string `json:"allergens"`
	Dislikes  []string `json:"dislikes"`
	Technique []string `json:"technique"`
	Effort    string   `json:"effort"`
}

// PlannerFields is the explicit projection shared by the consent notice and
// the provider request. Neither type includes local identifiers or saved meals.
func (input GenerationRequest) PlannerFields() PlannerSharedFields {
	return PlannerSharedFields{
		Dates: input.Dates, Adults: input.Adults, Children: input.Children,
		MaxMinutes: input.MaxMinutes, Budget: input.Budget, Region: input.Region,
		Creativity: input.Creativity, CurrentDate: input.CurrentDate,
		Preferences: PlannerSharedPreferences(input.Preferences),
	}
}

type PlannerNotice struct {
	State          string              `json:"state"`
	NoticeRevision string              `json:"noticeRevision"`
	Deadline       time.Time           `json:"deadline"`
	Fields         PlannerSharedFields `json:"fields"`
	Recipients     []string            `json:"recipients"`
	Stages         []string            `json:"stages"`
}

type PlannerRequestStatus struct {
	State     string     `json:"state"`
	Deadline  *time.Time `json:"deadline,omitempty"`
	Operation *Operation `json:"operation,omitempty"`
}
