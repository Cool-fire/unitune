package aws

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestDeleteImages(t *testing.T) {
	var tags []string
	for i := range 101 {
		tags = append(tags, fmt.Sprint("v", i))
	}
	for name, tc := range map[string]struct{ failure, wantErr string }{
		"deleted":      {"", ""},
		"already gone": {`{"failureCode":"ImageNotFound","imageId":{"imageTag":"v1"}}`, ""},
		"refused":      {`{"failureCode":"ImageReferencedByManifestList","failureReason":"in use","imageId":{"imageTag":"v1"}}`, "v1: in use"},
	} {
		t.Run(name, func(t *testing.T) {
			var deleted []string
			cfg := fakeAWS(t, func(body string) (int, string) {
				var input struct {
					RepositoryName string
					ImageIds       []map[string]string
				}
				if err := json.Unmarshal([]byte(body), &input); err != nil || input.RepositoryName != "unitune" || len(input.ImageIds) > 100 {
					t.Errorf("got %s, %v", body, err)
				}
				for _, id := range input.ImageIds {
					if len(id) != 1 {
						t.Errorf("deletes by more than the tag: %v", id)
					}
					deleted = append(deleted, id["imageTag"])
				}
				return 200, `{"imageIds":[{"imageTag":"v0"}],"failures":[` + tc.failure + `]}`
			})
			count, left, err := DeleteImages(t.Context(), cfg, "unitune", tags)
			if (tc.wantErr == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("got %v, want %q", err, tc.wantErr)
			}
			if tc.wantErr == "" && left != nil || tc.wantErr != "" && !slices.Equal(left, tags[1:]) { // v0 is confirmed
				t.Errorf("reports %v as left", left)
			}
			if count != 2 { // one per request
				t.Errorf("counted %d", count)
			}
			if strings.Join(deleted, " ") != strings.Join(tags, " ") {
				t.Errorf("deleted %v", deleted)
			}
		})
	}
	if _, _, err := DeleteImages(t.Context(), aws.Config{}, "unitune", nil); err != nil { // sends nothing
		t.Error(err)
	}
}
