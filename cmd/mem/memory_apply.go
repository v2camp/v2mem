package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/v2camp/v2mem/internal/index"
	"github.com/v2camp/v2mem/internal/memory"
)

type memoryApplyReport struct {
	Modified int `json:"modified"`
	Deleted  int `json:"deleted"`
	Merged   int `json:"merged"`
	Created  int `json:"created"`
}

func applyMemoryPatch(input map[string]any) (memoryApplyReport, error) {
	var report memoryApplyReport
	paths := defaultNewHookPaths()
	doc, err := memory.Parse(paths.MemoryPath)
	if err != nil {
		return report, err
	}
	byID := map[string]memory.Entry{}
	for _, entry := range doc.Entries {
		byID[entry.ID] = entry
	}
	var patch memory.Patch
	deleteIDs := map[string]bool{}
	var evictions []memory.EvictionRecord
	now := time.Now().UTC().Format(time.RFC3339)

	modify, _ := input["modify"].([]any)
	for i, raw := range modify {
		op, _ := raw.(map[string]any)
		id, _ := op["id"].(string)
		content, _ := op["content"].(string)
		entry, ok := byID[id]
		if !ok || entry.Status == "withdrawn" {
			return report, fmt.Errorf("modify[%d]: memory %q not found", i, id)
		}
		content = strings.TrimSpace(content)
		if err := memory.ValidateContent(content); err != nil {
			return report, fmt.Errorf("modify[%d]: %w", i, err)
		}
		entry.Content = content
		patch.Upsert = append(patch.Upsert, entry)
		report.Modified++
	}

	deleteList, _ := input["delete"].([]any)
	for i, raw := range deleteList {
		id, _ := raw.(string)
		entry, ok := byID[id]
		if !ok || entry.Status == "withdrawn" {
			return report, fmt.Errorf("delete[%d]: memory %q not found", i, id)
		}
		if !deleteIDs[id] {
			deleteIDs[id] = true
			patch.Delete = append(patch.Delete, id)
			evictions = append(evictions, memory.EvictionRecord{
				ID: "ev_" + id, Content: entry.Content, Reason: memory.EvictionUserDeleted,
				Project: entry.Project, Source: "memory_apply", CreatedAt: now,
			})
			report.Deleted++
		}
	}

	merge, _ := input["merge"].([]any)
	for i, raw := range merge {
		op, _ := raw.(map[string]any)
		ids, err := toStringSlice(op["ids"])
		if err != nil || len(ids) == 0 {
			return report, fmt.Errorf("merge[%d]: ids are required", i)
		}
		content, _ := op["content"].(string)
		content = strings.TrimSpace(content)
		if err := memory.ValidateContent(content); err != nil {
			return report, fmt.Errorf("merge[%d]: %w", i, err)
		}
		first := memory.Entry{}
		for _, id := range ids {
			entry, ok := byID[id]
			if !ok || entry.Status == "withdrawn" {
				return report, fmt.Errorf("merge[%d]: memory %q not found", i, id)
			}
			if first.Project == "" {
				first = entry
			}
			if !deleteIDs[id] {
				deleteIDs[id] = true
				patch.Delete = append(patch.Delete, id)
				evictions = append(evictions, memory.EvictionRecord{
					ID: "ev_" + id, Content: entry.Content, Reason: memory.EvictionUserDeleted,
					Project: entry.Project, Source: "memory_apply", CreatedAt: now,
				})
			}
		}
		id, err := memory.NewID()
		if err != nil {
			return report, err
		}
		patch.Upsert = append(patch.Upsert, memory.Entry{
			ID: id, Project: first.Project, Date: first.Date, Content: content,
		})
		report.Merged++
		report.Created++
	}
	if report.Modified == 0 && report.Deleted == 0 && report.Merged == 0 {
		return report, errors.New("memory_apply requires at least one modify/delete/merge operation")
	}
	for _, record := range evictions {
		if err := memory.AppendEviction(paths.EvictionPath, record); err != nil {
			return report, err
		}
	}
	if _, err := memory.ApplyPatch(paths.MemoryPath, patch); err != nil {
		return report, err
	}
	if err := index.Rebuild(paths.MemoryPath, paths.IndexPath); err != nil {
		return report, err
	}
	return report, nil
}

func toStringSlice(v any) ([]string, error) {
	raw, ok := v.([]any)
	if !ok {
		return nil, errors.New("expected string array")
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		s, ok := item.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, errors.New("array contains non-string")
		}
		out = append(out, s)
	}
	return out, nil
}
