package main

import (
	"sort"

	"loom/internal/agent/providers"
)

type taskListCounts struct {
	Unit           string                      `json:"unit"`
	Total          int                         `json:"total"`
	ByStatus       map[string]int              `json:"by_status"`
	ByProfileModel []taskListProfileModelCount `json:"by_profile_model"`
}

type taskListProfileModelCount struct {
	Profile  *string        `json:"profile"`
	Model    *string        `json:"model"`
	Total    int            `json:"total"`
	ByStatus map[string]int `json:"by_status"`
}

func taskListStatusCounts() map[string]int {
	// Keep the three unfinished states visible even for an empty selection.
	return map[string]int{providers.TaskRunning: 0, providers.TaskStarting: 0, providers.TaskQueued: 0}
}

// countTaskList formats the already selected metadata from one list read.
// Profile/model come only from their recorded fields; null means unrecorded.
func countTaskList(tasks []providers.TaskMeta, latestOnly bool) taskListCounts {
	out := taskListCounts{Unit: "executions", Total: len(tasks), ByStatus: taskListStatusCounts(), ByProfileModel: []taskListProfileModelCount{}}
	if latestOnly {
		out.Unit = "families"
	}
	groups := map[[2]string]*taskListProfileModelCount{}
	for _, t := range tasks {
		out.ByStatus[t.Status]++
		key := [2]string{t.Profile, t.Model}
		group := groups[key]
		if group == nil {
			group = &taskListProfileModelCount{ByStatus: taskListStatusCounts()}
			if t.Profile != "" {
				group.Profile = &t.Profile
			}
			if t.Model != "" {
				group.Model = &t.Model
			}
			groups[key] = group
		}
		group.Total++
		group.ByStatus[t.Status]++
	}
	keys := make([][2]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	for _, key := range keys {
		out.ByProfileModel = append(out.ByProfileModel, *groups[key])
	}
	return out
}
