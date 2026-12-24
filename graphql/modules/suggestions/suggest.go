// Package suggestions builds the "Suggested Organizations" report: it reads the
// SBOMs behind a user's My Software and names the upstream organizations those
// packages come from that the user is not monitoring yet.
package suggestions

import (
	"net/url"
	"sort"
	"strings"

	"github.com/ortelius/ortelius/v12/util"
)

const (
	sampleSize      = 8  // packages and releases listed per suggestion
	maxNotTracked   = 50 // untracked organizations returned, best first
	providerGitHub  = "github"
	providerGitLab  = "gitlab"
	unknownSeverity = "UNKNOWN"
)

// Repo is a source repository identified from SBOM evidence.
type Repo struct {
	Provider string `json:"provider"`
	Owner    string `json:"owner"`
	Name     string `json:"name"`
}

// ExternalRef is a CycloneDX externalReferences entry.
type ExternalRef struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

// Component is the part of a CycloneDX component the report reads.
type Component struct {
	Purl string        `json:"purl"`
	Refs []ExternalRef `json:"refs"`
}

// Vuln is a known vulnerability of a release, tied to a base package URL.
type Vuln struct {
	ID       string `json:"id"`
	Package  string `json:"package"`
	Severity string `json:"severity"`
}

// Release is one latest release in My Software.
type Release struct {
	Name       string      `json:"name"`
	Version    string      `json:"version"`
	HasSBOM    bool        `json:"has_sbom"`
	Components []Component `json:"components"`
	Vulns      []Vuln      `json:"vulns"`
}

// Suggestion is one organization the user could add to My Software.
type Suggestion struct {
	Org                string         `json:"org"`
	Repos              []Repo         `json:"repos"`
	PackageCount       int            `json:"package_count"`
	Packages           []string       `json:"packages"`
	ReleaseCount       int            `json:"release_count"`
	Releases           []string       `json:"releases"`
	VulnerabilityCount int            `json:"vulnerability_count"`
	Severities         map[string]int `json:"severities"`
}

// Report is the suggestedOrganizations response.
type Report struct {
	ReleasesAnalyzed    int          `json:"releases_analyzed"`
	ReleasesWithoutSBOM int          `json:"releases_without_sbom"`
	PackagesTotal       int          `json:"packages_total"`
	PackagesMapped      int          `json:"packages_mapped"`
	Available           []Suggestion `json:"available"`   // published in Ortelius already
	NotTracked          []Suggestion `json:"not_tracked"` // seen in SBOMs only
	NotTrackedTotal     int          `json:"not_tracked_total"`
}

// SourceRepo identifies the repository a component is built from. It only uses
// what the SBOM states: a vcs or website reference, or a package URL that is
// itself a repository path. It never guesses from the package name.
func SourceRepo(c Component) (Repo, bool) {
	for _, want := range []string{"vcs", "website"} {
		for _, ref := range c.Refs {
			if ref.Type == want {
				if r, ok := repoFromURL(ref.URL); ok {
					return r, true
				}
			}
		}
	}
	return repoFromPurl(c.Purl)
}

func repoFromURL(raw string) (Repo, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "git+")
	// Shorthand (github:owner/repo) and scp (git@github.com:owner/repo) forms.
	for prefix, repl := range map[string]string{
		"github:": "https://github.com/", "gitlab:": "https://gitlab.com/",
		"git@github.com:": "https://github.com/", "git@gitlab.com:": "https://gitlab.com/",
	} {
		if strings.HasPrefix(s, prefix) {
			s = repl + strings.TrimPrefix(s, prefix)
			break
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return Repo{}, false
	}
	return repoFromPath(u.Hostname() + "/" + strings.Trim(u.Path, "/"))
}

// repoFromPath reads "host/owner/repo[/...]".
func repoFromPath(path string) (Repo, bool) {
	parts := strings.Split(path, "/")
	if len(parts) < 3 {
		return Repo{}, false
	}
	var provider string
	switch strings.ToLower(parts[0]) {
	case "github.com", "www.github.com":
		provider = providerGitHub
	case "gitlab.com", "www.gitlab.com":
		provider = providerGitLab
	case "golang.org":
		// golang.org/x/<name> is mirrored at github.com/golang/<name>.
		if parts[1] == "x" {
			return Repo{Provider: providerGitHub, Owner: "golang", Name: parts[2]}, true
		}
		return Repo{}, false
	default:
		return Repo{}, false
	}
	owner, name := parts[1], strings.TrimSuffix(parts[2], ".git")
	switch strings.ToLower(owner) {
	case "", "sponsors", "orgs", "apps":
		return Repo{}, false
	}
	if name == "" {
		return Repo{}, false
	}
	return Repo{Provider: provider, Owner: owner, Name: name}, true
}

func repoFromPurl(purl string) (Repo, bool) {
	p, err := util.ParsePURL(purl)
	if err != nil {
		return Repo{}, false
	}
	path := strings.Trim(p.Namespace+"/"+p.Name, "/")
	switch strings.ToLower(p.Type) {
	case "golang":
		return repoFromPath(path)
	case "github", "githubactions":
		return repoFromPath("github.com/" + path)
	}
	return Repo{}, false
}

// BasePurl is the versionless package URL that vulnerabilities are tied to.
func BasePurl(purl string) string { return basePurl(purl) }

func basePurl(purl string) string {
	cleaned, err := util.CleanPURL(purl)
	if err != nil {
		return ""
	}
	base, err := util.GetStandardBasePURL(cleaned)
	if err != nil {
		return ""
	}
	return base
}

type tally struct {
	org      string
	repos    map[string]Repo
	packages map[string]bool
	releases map[string]bool
	vulns    map[string]string // id -> severity
}

// Compute builds the report. covered holds the organizations already in My
// Software; catalog holds the organizations published in Ortelius. Organization
// names are compared without regard to case.
func Compute(releases []Release, covered, catalog []string) Report {
	rep := Report{Available: []Suggestion{}, NotTracked: []Suggestion{}}
	skip := map[string]bool{}
	for _, o := range covered {
		skip[strings.ToLower(o)] = true
	}
	published := map[string]string{}
	for _, o := range catalog {
		published[strings.ToLower(o)] = o
	}

	all, mapped := map[string]bool{}, map[string]bool{}
	orgs := map[string]*tally{}

	for _, r := range releases {
		rep.ReleasesAnalyzed++
		if !r.HasSBOM {
			rep.ReleasesWithoutSBOM++
			continue
		}
		vulnsByPkg := map[string][]Vuln{}
		for _, v := range r.Vulns {
			key := strings.ToLower(v.Package)
			vulnsByPkg[key] = append(vulnsByPkg[key], v)
		}
		release := r.Name + ":" + r.Version

		for _, c := range r.Components {
			base := basePurl(c.Purl)
			if base == "" {
				continue
			}
			all[base] = true
			repo, ok := SourceRepo(c)
			if !ok {
				continue
			}
			mapped[base] = true
			key := strings.ToLower(repo.Owner)
			if skip[key] {
				continue
			}
			t := orgs[key]
			if t == nil {
				t = &tally{org: repo.Owner, repos: map[string]Repo{}, packages: map[string]bool{},
					releases: map[string]bool{}, vulns: map[string]string{}}
				orgs[key] = t
			}
			t.repos[strings.ToLower(repo.Provider+"/"+repo.Owner+"/"+repo.Name)] = repo
			t.packages[base] = true
			t.releases[release] = true
			for _, v := range vulnsByPkg[base] {
				severity := strings.ToUpper(v.Severity)
				if severity == "" {
					severity = unknownSeverity
				}
				t.vulns[v.ID] = severity
			}
		}
	}
	rep.PackagesTotal, rep.PackagesMapped = len(all), len(mapped)

	for key, t := range orgs {
		s := Suggestion{
			Org:          t.org,
			PackageCount: len(t.packages), Packages: sample(t.packages),
			ReleaseCount: len(t.releases), Releases: sample(t.releases),
			VulnerabilityCount: len(t.vulns), Severities: map[string]int{},
		}
		for _, severity := range t.vulns {
			s.Severities[severity]++
		}
		for _, k := range sortedKeys(t.repos) {
			s.Repos = append(s.Repos, t.repos[k])
		}
		if name, ok := published[key]; ok {
			s.Org = name
			rep.Available = append(rep.Available, s)
		} else {
			rep.NotTracked = append(rep.NotTracked, s)
		}
	}
	rank(rep.Available)
	rank(rep.NotTracked)
	rep.NotTrackedTotal = len(rep.NotTracked)
	if len(rep.NotTracked) > maxNotTracked {
		rep.NotTracked = rep.NotTracked[:maxNotTracked]
	}
	return rep
}

// rank puts the organizations behind the most vulnerabilities first, then the
// most widely used.
func rank(s []Suggestion) {
	sort.Slice(s, func(i, j int) bool {
		a, b := s[i], s[j]
		for _, sev := range []string{"CRITICAL", "HIGH"} {
			if a.Severities[sev] != b.Severities[sev] {
				return a.Severities[sev] > b.Severities[sev]
			}
		}
		if a.VulnerabilityCount != b.VulnerabilityCount {
			return a.VulnerabilityCount > b.VulnerabilityCount
		}
		if a.ReleaseCount != b.ReleaseCount {
			return a.ReleaseCount > b.ReleaseCount
		}
		if a.PackageCount != b.PackageCount {
			return a.PackageCount > b.PackageCount
		}
		return strings.ToLower(a.Org) < strings.ToLower(b.Org)
	})
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sample(m map[string]bool) []string {
	keys := sortedKeys(m)
	if len(keys) > sampleSize {
		keys = keys[:sampleSize]
	}
	return keys
}
