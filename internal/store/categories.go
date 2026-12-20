package store

import (
	"encoding/json"

	"github.com/chenbin3625/OpenSync-fnOS/internal/filecategory"
)

// encodeExcludedCategories validates t.ExcludedCategories in place and returns its JSON column value.
func encodeExcludedCategories(t *SyncTask) (string, error) {
	ids, err := filecategory.NormalizeCategories(t.ExcludedCategories)
	if err != nil {
		return "", err
	}
	t.ExcludedCategories = ids
	raw, err := json.Marshal(ids)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// decodeExcludedCategories reads the JSON column leniently: unknown IDs from a
// newer build are dropped so an older binary still loads the task.
func decodeExcludedCategories(raw string) []string {
	if raw == "" || raw == "[]" {
		return []string{}
	}
	var ids []string
	_ = json.Unmarshal([]byte(raw), &ids)
	valid := make([]string, 0, len(ids))
	for _, id := range ids {
		if filecategory.IsValid(id) {
			valid = append(valid, id)
		}
	}
	out, err := filecategory.NormalizeCategories(valid)
	if err != nil {
		return []string{}
	}
	return out
}
