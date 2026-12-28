package v1

import (
	"testing"

	"oneimg/backend/models"
)

func TestEverySettingBelongsToOneGroup(t *testing.T) {
	owner := map[string]string{}
	for group, keys := range settingGroupKeys {
		for _, key := range keys {
			if other, ok := owner[key]; ok {
				t.Errorf("%s is in both %s and %s", key, other, group)
			}
			owner[key] = group
		}
	}
	all := settingsMap(models.Settings{})
	for key := range all {
		if owner[key] == "" {
			t.Errorf("%s has no group, so GET and PATCH /settings omit it", key)
		}
	}
	for key := range owner {
		if _, ok := all[key]; !ok {
			t.Errorf("%s has no value", key)
		}
	}
}
