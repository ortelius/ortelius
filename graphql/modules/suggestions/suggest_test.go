package suggestions

import "testing"

func TestSourceRepo(t *testing.T) {
	vcs := func(u string) Component {
		return Component{Purl: "pkg:npm/x@1.0.0", Refs: []ExternalRef{{Type: "vcs", URL: u}}}
	}
	cases := []struct {
		name string
		in   Component
		want string // "" means unidentified
	}{
		{"golang module", Component{Purl: "pkg:golang/github.com/gofiber/fiber@v3.0.0"}, "github/gofiber/fiber"},
		{"golang submodule", Component{Purl: "pkg:golang/github.com/aws/aws-sdk-go-v2/service/s3@v1.0.0"}, "github/aws/aws-sdk-go-v2"},
		{"golang.org/x", Component{Purl: "pkg:golang/golang.org/x/net@v0.1.0"}, "github/golang/net"},
		{"github purl", Component{Purl: "pkg:github/actions/checkout@v4"}, "github/actions/checkout"},
		{"git+https", vcs("git+https://github.com/expressjs/express.git"), "github/expressjs/express"},
		{"scp form", vcs("git@github.com:lodash/lodash.git"), "github/lodash/lodash"},
		{"shorthand", vcs("github:chalk/chalk"), "github/chalk/chalk"},
		{"gitlab", vcs("https://gitlab.com/gnutls/libtasn1"), "gitlab/gnutls/libtasn1"},
		{"other host", vcs("https://example.com/a/b"), ""},
		{"lookalike host", vcs("https://github.com.evil.example/a/b"), ""},
		{"sponsors page", vcs("https://github.com/sponsors/someone"), ""},
		{"name alone is not evidence", Component{Purl: "pkg:npm/express@4.0.0"}, ""},
	}
	for _, c := range cases {
		got := ""
		if r, ok := SourceRepo(c.in); ok {
			got = r.Provider + "/" + r.Owner + "/" + r.Name
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCompute(t *testing.T) {
	fiber := Component{Purl: "pkg:golang/github.com/gofiber/fiber@v3.0.0"}
	zap := Component{Purl: "pkg:golang/github.com/uber-go/zap@v1.0.0"}
	own := Component{Purl: "pkg:golang/github.com/Acme/lib@v1.0.0"}
	releases := []Release{
		{Name: "acme/api", Version: "1", HasSBOM: true,
			Components: []Component{fiber, zap, own, {Purl: "pkg:npm/express@4.0.0"}},
			Vulns:      []Vuln{{ID: "CVE-1", Package: "pkg:golang/github.com/gofiber/fiber", Severity: "high"}}},
		{Name: "acme/web", Version: "2", HasSBOM: true, Components: []Component{zap}},
		{Name: "acme/old", Version: "3"},
	}

	rep := Compute(releases, []string{"acme"}, []string{"Uber-Go"})

	if rep.ReleasesAnalyzed != 3 || rep.ReleasesWithoutSBOM != 1 {
		t.Fatalf("releases: %+v", rep)
	}
	if rep.PackagesTotal != 4 || rep.PackagesMapped != 3 {
		t.Fatalf("packages: total %d mapped %d", rep.PackagesTotal, rep.PackagesMapped)
	}
	if len(rep.Available) != 1 || rep.Available[0].Org != "Uber-Go" || rep.Available[0].ReleaseCount != 2 {
		t.Fatalf("available: %+v", rep.Available)
	}
	if len(rep.NotTracked) != 1 || rep.NotTracked[0].Org != "gofiber" ||
		rep.NotTracked[0].Severities["HIGH"] != 1 {
		t.Fatalf("not tracked: %+v", rep.NotTracked)
	}
}
