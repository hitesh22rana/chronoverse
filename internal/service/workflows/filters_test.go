//nolint:testpackage // Tests the internal filter validator directly.
package workflows

import (
	"strings"
	"testing"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
)

func TestValidateFilters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		filters *workflowsmodel.ListWorkflowsFilters
		wantErr bool
	}{
		{name: "omitted filters", filters: nil},
		{
			name:    "query at 100 characters",
			filters: &workflowsmodel.ListWorkflowsFilters{Query: strings.Repeat("a", 100)},
		},
		{
			name:    "query over 100 characters",
			filters: &workflowsmodel.ListWorkflowsFilters{Query: strings.Repeat("a", 101)},
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := validateFilters(test.filters)
			if test.wantErr && err == nil {
				t.Fatal("expected validation error")
			}
			if !test.wantErr && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}
}
