package products

import (
	"testing"

	"github.com/ortelius/ortelius/v12/graphql/modules/suggestions"
)

func TestBuildSuggestions(t *testing.T) {
	releases := []productSBOM{{Name: "acme/app", Org: "acme", HasSBOM: true,
		Vulns: []suggestions.Vuln{{ID: "CVE-1", Package: "pkg:golang/github.com/other/lib", Severity: "high"}},
		Components: []suggestions.Component{
			{Purl: "pkg:golang/github.com/other/lib@v1.2.0"},
			{Purl: "pkg:golang/github.com/gone/thing@v0.1.0"},
		}}}
	rep := buildSuggestions(releases, []candidate{
		{Name: "acme/app", Org: "acme", Versions: []string{"2.0.0"}},
		{Name: "acme/job", Org: "acme", Versions: []string{"1.0.0"}},
		{Name: "Other/Lib", Org: "Other", Versions: []string{"1.3.0", "1.2.0"}},
	})

	if len(rep.Available) != 2 {
		t.Fatalf("available: %+v", rep.Available)
	}
	lib, job := rep.Available[0], rep.Available[1]
	if lib.Name != "Other/Lib" || lib.SBOMVersion != "1.2.0" || lib.High != 1 || lib.PackageCount != 1 {
		t.Errorf("dependency: %+v", lib)
	}
	if job.Name != "acme/job" || len(job.UsedBy) != 0 {
		t.Errorf("same org: %+v", job)
	}
	if len(rep.NotTracked) != 1 || rep.NotTracked[0].Name != "gone/thing" || rep.NotTracked[0].Provider != "github" {
		t.Errorf("not tracked: %+v", rep.NotTracked)
	}
}
