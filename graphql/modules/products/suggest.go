package products

import (
	"context"
	"sort"
	"strings"

	"github.com/ortelius/ortelius/v12/database"
	"github.com/ortelius/ortelius/v12/graphql/modules/suggestions"
	"github.com/ortelius/ortelius/v12/model"
	"github.com/ortelius/ortelius/v12/util"
)

const (
	sampleSize    = 8 // packages listed per card
	maxAvailable  = 30
	maxNotTracked = 10
)

// The SBOM components of each release currently in the product, resolved the
// same way the product page resolves it (pinned version or @latest).
const productSBOMQuery = `
FOR p IN product
	FILTER p._key == @key AND p.userid == @userid
	FOR item IN (p.releases || [])
		LET r = FIRST(
			FOR rel IN release
				FILTER rel.name == item.name
				FILTER item.version == @latest OR rel.version == item.version
				FILTER rel.is_public == true OR rel.org IN @userOrgs
				SORT rel.is_latest == true DESC, rel.version_major DESC, rel.version_minor DESC,
					rel.version_patch DESC, rel.builddate DESC, rel.version DESC
				LIMIT 1
				RETURN rel
		)
		LET sbomId = r == null ? null : FIRST(FOR e IN release2sbom FILTER e._from == r._id LIMIT 1 RETURN e._to)
		LET sbom = sbomId == null ? null : DOCUMENT(sbomId)
		RETURN {
			name: item.name,
			org: r.org,
			has_sbom: sbom != null,
			vulns: (
				FOR e IN release2cve
					FILTER r != null AND e._from == r._id
					RETURN { id: e.cve_id, package: e.package_base, severity: e.severity_rating }
			),
			components: (
				FOR c IN (IS_ARRAY(sbom.content.components) ? sbom.content.components : [])
					FILTER c.purl != null
					RETURN { purl: c.purl, refs: IS_ARRAY(c.externalReferences) ? c.externalReferences : [] }
			)
		}
`

// Visible releases that either match an SBOM repository or share an org.
const suggestionQuery = `
FOR r IN release
	FILTER r.is_public == true OR r.org IN @userOrgs
	FILTER r.org IN @orgs OR LOWER(r.name) IN @names
	COLLECT name = r.name, org = r.org, version = r.version
		AGGREGATE latest = MAX(r.is_latest == true ? 1 : 0), major = MAX(r.version_major),
			minor = MAX(r.version_minor), patch = MAX(r.version_patch), built = MAX(r.builddate)
	COLLECT releaseName = name, releaseOrg = org
		INTO rows = { version, latest, major, minor, patch, built }
	LET versions = (
		FOR v IN rows
			SORT v.latest DESC, v.major DESC, v.minor DESC, v.patch DESC, v.built DESC, v.version DESC
			RETURN v.version
	)
	RETURN { name: releaseName, org: releaseOrg, versions: versions }
`

type productSBOM struct {
	Name       string                  `json:"name"`
	Org        string                  `json:"org"`
	HasSBOM    bool                    `json:"has_sbom"`
	Components []suggestions.Component `json:"components"`
	Vulns      []suggestions.Vuln      `json:"vulns"`
}

type candidate struct {
	Name     string   `json:"name"`
	Org      string   `json:"org"`
	Versions []string `json:"versions"` // newest first
}

// suggested is one card: a release that can be added, or (Provider set) a
// source repository that has no release in Ortelius yet.
type suggested struct {
	Name               string   `json:"name"`
	Provider           string   `json:"provider"`
	Versions           []string `json:"versions"`     // newest first
	SBOMVersion        string   `json:"sbom_version"` // version an SBOM lists, if Ortelius has it
	UsedBy             []string `json:"used_by"`
	Packages           []string `json:"packages"` // sample
	PackageCount       int      `json:"package_count"`
	VulnerabilityCount int      `json:"vulnerability_count"`
	Critical           int      `json:"critical"`
	High               int      `json:"high"`
	Medium             int      `json:"medium"`
	Low                int      `json:"low"`
}

type suggestionReport struct {
	ReleasesAnalyzed    int         `json:"releases_analyzed"`
	ReleasesWithoutSBOM int         `json:"releases_without_sbom"`
	PackagesTotal       int         `json:"packages_total"`
	PackagesMapped      int         `json:"packages_mapped"`
	Available           []suggested `json:"available"`
	NotTracked          []suggested `json:"not_tracked"`
	NotTrackedTotal     int         `json:"not_tracked_total"`
}

type evidence struct {
	repo     suggestions.Repo
	usedBy   map[string]bool
	packages map[string]bool
	versions map[string]bool
	vulns    map[string]string // id -> severity
}

// repoEvidence collects what the product's SBOMs say about each source
// repository, keyed by lower-case "owner/name".
func repoEvidence(releases []productSBOM) (map[string]*evidence, suggestionReport) {
	rep := suggestionReport{Available: []suggested{}, NotTracked: []suggested{}}
	all, mapped, repos := map[string]bool{}, map[string]bool{}, map[string]*evidence{}

	for _, r := range releases {
		rep.ReleasesAnalyzed++
		if !r.HasSBOM {
			rep.ReleasesWithoutSBOM++
		}
		vulns := map[string][]suggestions.Vuln{}
		for _, v := range r.Vulns {
			key := strings.ToLower(v.Package)
			vulns[key] = append(vulns[key], v)
		}
		for _, c := range r.Components {
			base := suggestions.BasePurl(c.Purl)
			if base == "" {
				continue
			}
			all[base] = true
			repo, ok := suggestions.SourceRepo(c)
			if !ok {
				continue
			}
			mapped[base] = true
			key := strings.ToLower(repo.Owner + "/" + repo.Name)
			e := repos[key]
			if e == nil {
				e = &evidence{repo: repo, usedBy: map[string]bool{}, packages: map[string]bool{},
					versions: map[string]bool{}, vulns: map[string]string{}}
				repos[key] = e
			}
			e.usedBy[r.Name] = true
			e.packages[base] = true
			if p, err := util.ParsePURL(c.Purl); err == nil && p.Version != "" {
				e.versions[strings.TrimPrefix(p.Version, "v")] = true
			}
			for _, v := range vulns[base] {
				e.vulns[v.ID] = strings.ToUpper(v.Severity)
			}
		}
	}
	rep.PackagesTotal, rep.PackagesMapped = len(all), len(mapped)
	return repos, rep
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func card(name string, e *evidence) suggested {
	s := suggested{Name: name, Versions: []string{}, UsedBy: []string{}, Packages: []string{}}
	if e == nil {
		return s
	}
	s.UsedBy = sortedKeys(e.usedBy)
	packages := sortedKeys(e.packages)
	s.PackageCount = len(packages)
	s.Packages = packages[:min(len(packages), sampleSize)]
	s.VulnerabilityCount = len(e.vulns)
	for _, severity := range e.vulns {
		switch severity {
		case "CRITICAL":
			s.Critical++
		case "HIGH":
			s.High++
		case "MEDIUM":
			s.Medium++
		case "LOW":
			s.Low++
		}
	}
	return s
}

// rank orders cards like Suggested Organizations: most severe first, then the
// most widely used.
func rank(s []suggested) {
	sort.Slice(s, func(i, j int) bool {
		a, b := s[i], s[j]
		for _, d := range []int{
			a.Critical - b.Critical, a.High - b.High, a.VulnerabilityCount - b.VulnerabilityCount,
			len(a.UsedBy) - len(b.UsedBy), a.PackageCount - b.PackageCount,
		} {
			if d != 0 {
				return d > 0
			}
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
}

// buildSuggestions splits the suggestions into releases that can be added now
// and repositories Ortelius has no release for.
func buildSuggestions(releases []productSBOM, candidates []candidate) suggestionReport {
	repos, rep := repoEvidence(releases)
	have, orgs, found := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, r := range releases {
		have[strings.ToLower(r.Name)] = true
		orgs[r.Org] = true
	}

	for _, c := range candidates {
		key := strings.ToLower(c.Name)
		found[key] = true
		e := repos[key]
		if have[key] || (e == nil && !orgs[c.Org]) {
			continue
		}
		s := card(c.Name, e)
		s.Versions = c.Versions
		if e != nil {
			for _, v := range c.Versions { // newest matching version wins
				if e.versions[strings.TrimPrefix(v, "v")] {
					s.SBOMVersion = v
					break
				}
			}
		}
		rep.Available = append(rep.Available, s)
	}

	for key, e := range repos {
		if !found[key] && !have[key] {
			s := card(e.repo.Owner+"/"+e.repo.Name, e)
			s.Provider = e.repo.Provider
			rep.NotTracked = append(rep.NotTracked, s)
		}
	}

	rank(rep.Available)
	rank(rep.NotTracked)
	rep.NotTrackedTotal = len(rep.NotTracked)
	rep.Available = rep.Available[:min(len(rep.Available), maxAvailable)]
	rep.NotTracked = rep.NotTracked[:min(len(rep.NotTracked), maxNotTracked)]
	return rep
}

func productSuggestions(ctx context.Context, db database.DBConnection, key string) (interface{}, error) {
	user, err := currentUser(ctx, db)
	if err != nil {
		return nil, err
	}
	releases, err := query[productSBOM](ctx, db, productSBOMQuery, map[string]interface{}{
		"key": key, "userid": user.Key, "userOrgs": user.Orgs, "latest": model.LatestVersion,
	})
	if err != nil {
		return nil, err
	}

	repos, _ := repoEvidence(releases)
	names, orgs := []string{}, []string{}
	for name := range repos {
		names = append(names, name)
	}
	for _, r := range releases {
		if r.Org != "" {
			orgs = append(orgs, r.Org)
		}
	}
	candidates, err := query[candidate](ctx, db, suggestionQuery, map[string]interface{}{
		"names": names, "orgs": orgs, "userOrgs": user.Orgs,
	})
	if err != nil {
		return nil, err
	}
	return buildSuggestions(releases, candidates), nil
}
