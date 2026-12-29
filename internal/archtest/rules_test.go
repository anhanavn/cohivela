package archtest

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

// The classes of packages. A rule names a class or an import path.
const (
	platform = "platform"
	domain   = "domain"
	adapter  = "adapter"
	app      = "app"
	command  = "cmd"
	archTest = "archtest"
)

const (
	cli     = "internal/adapter/cli"
	client  = "internal/adapter/client"
	httpAPI = "internal/adapter/httpapi"
	login   = "internal/adapter/login"
	mcp     = "internal/adapter/mcp"

	brief    = "internal/brief"
	decision = "internal/decision"
	task     = "internal/task"
	tenancy  = "internal/tenancy"
	validity = "internal/validity"
)

// packages classifies every package under internal/. A <package>test helper is
// not listed: it takes the class and the rules of its parent.
var packages = map[string]string{
	"internal/platform/clock":       platform,
	"internal/platform/config":      platform,
	"internal/platform/errs":        platform,
	"internal/platform/hashing":     platform,
	"internal/platform/idempotency": platform,
	"internal/platform/ids":         platform,
	"internal/platform/migrations":  platform,
	"internal/platform/postgres":    platform,
	"internal/platform/text":        platform,

	brief:    domain,
	decision: domain,
	task:     domain,
	tenancy:  domain,
	validity: domain,

	cli:                     adapter,
	client:                  adapter,
	httpAPI:                 adapter,
	login:                   adapter,
	mcp:                     adapter,
	"internal/adapter/wire": adapter,

	"internal/app":      app,
	"internal/archtest": archTest,
}

// unbuilt lists the packages that are designed and do not exist yet. They are
// classified in advance so that their rules apply from their first file.
var unbuilt = []string{mcp}

// A rule forbids the packages selected by from, less exceptFrom, to import
// those selected by to, less exceptTo. An empty from selects every package. A
// selector is a class, or an import path that also covers the paths below it.
type rule struct {
	id                             string
	from, exceptFrom, to, exceptTo []string
}

var rules = []rule{
	{id: "GO-LAYOUT-05", from: []string{platform}, to: []string{domain, adapter, app}},
	{id: "GO-LAYOUT-06", from: []string{domain}, to: []string{adapter, app, command}},
	{id: "GO-LAYOUT-07", exceptFrom: []string{adapter}, to: []string{"net/http", "github.com/modelcontextprotocol/go-sdk"}},
	{id: "GO-LAYOUT-08", from: []string{domain}, exceptFrom: []string{brief, validity}, to: []string{domain}, exceptTo: []string{tenancy}},
	// brief may import every other domain module there is, so this rule cannot
	// fire until a module is added that brief must not depend on.
	{id: "GO-LAYOUT-08", from: []string{brief}, to: []string{domain}, exceptTo: []string{tenancy, task, decision, validity}},
	{id: "GO-LAYOUT-08", from: []string{validity}, to: []string{domain}, exceptTo: []string{tenancy, decision}},
	{id: "GO-LAYOUT-09", from: []string{adapter}, to: []string{"internal/platform/postgres", "internal/platform/idempotency"}},
	{id: "GO-LAYOUT-13", from: []string{client, login, mcp}, to: []string{app, httpAPI}},
	{id: "GO-LAYOUT-13", from: []string{client}, to: []string{domain}},
	{id: "GO-LAYOUT-13", from: []string{login, mcp}, to: []string{domain}, exceptTo: []string{tenancy}},
	{id: "GO-LAYOUT-13", exceptFrom: []string{cli}, to: []string{login}},
	{id: "GO-LAYOUT-13", from: []string{login}, to: []string{client}},
	{id: "GO-LAYOUT-13", exceptFrom: []string{httpAPI, login}, to: []string{"github.com/coreos/go-oidc"}},
	{id: "GO-LAYOUT-13", exceptFrom: []string{login}, to: []string{"golang.org/x/oauth2"}},
}

// A closureRule holds for everything the production files of its roots import,
// directly or through other packages of this module: a client of the API links
// neither the HTTP server nor the composition root, and neither the HTTP client
// nor MCP links the code that reads a stored login.
// Each root is in one rule only, so that its walk stops at everything it must
// not reach.
type closureRule struct {
	id        string
	roots     []string
	forbidden []string
}

var closureRules = []closureRule{
	{id: "GO-LAYOUT-13", roots: []string{client, mcp}, forbidden: []string{app, httpAPI, cli, login}},
	{id: "GO-LAYOUT-13", roots: []string{login}, forbidden: []string{app, httpAPI, cli}},
}

// source is one Go file and what it imports. Paths of this module, of the file
// and of its imports, are relative to the module root.
type source struct {
	file    string
	imports []string
}

func (s source) pkg() string  { return path.Dir(s.file) }
func (s source) isTest() bool { return strings.HasSuffix(s.file, "_test.go") }

type violation struct {
	rule     string
	file     string // the importing file
	imported string // empty when the package itself is at fault
	root     string // the package whose indirect imports include it, if any
}

func (v violation) String() string {
	if v.imported == "" {
		return fmt.Sprintf("%s: %s: package is not classified; add it to the table in internal/archtest",
			v.rule, v.file)
	}
	reached := ""
	if v.root != "" {
		reached = " (reached from " + v.root + ")"
	}
	return fmt.Sprintf("%s: %s imports %q%s, which is forbidden; fix the code, or change "+
		"architecture/08-system-design.md §8.6 through a decision record first (TEST-ARCH-03)",
		v.rule, v.file, v.imported, reached)
}

// unit returns the classified package whose rules bind pkg, and whether pkg is
// that package's test helper.
func unit(pkg string) (string, bool) {
	parent := path.Dir(pkg)
	if class(parent) != "" && path.Base(pkg) == path.Base(parent)+"test" {
		return parent, true
	}
	return pkg, false
}

func class(pkg string) string {
	if strings.HasPrefix(pkg, "cmd/") {
		return command
	}
	return packages[pkg]
}

func selects(selectors []string, pkg string) bool {
	return slices.ContainsFunc(selectors, func(s string) bool {
		return class(pkg) == s || pkg == s || strings.HasPrefix(pkg, s+"/")
	})
}

// check returns what the files break, at most once for each file and import.
func check(files []source) []violation {
	var found []violation
	for _, f := range files {
		from, fromHelper := unit(f.pkg())
		if class(from) == "" {
			found = append(found, violation{rule: "TEST-ARCH-02", file: f.file})
			continue
		}
		for _, imported := range f.imports {
			if id := forbidden(from, fromHelper, f.isTest(), imported); id != "" {
				found = append(found, violation{rule: id, file: f.file, imported: imported})
			}
		}
	}
	for _, v := range checkClosures(files) {
		i := slices.IndexFunc(found, func(o violation) bool { return o.file == v.file && o.imported == v.imported })
		switch {
		case i < 0:
			found = append(found, v)
		case found[i].root == "":
			found[i].root = v.root
		}
	}
	return found
}

// forbidden returns the ID of the first rule that the import breaks, or "".
func forbidden(from string, fromHelper, isTest bool, imported string) string {
	to, toHelper := unit(imported)
	switch {
	case toHelper:
		if isTest || fromHelper {
			return ""
		}
		return "GO-LAYOUT-12"
	case to == from:
		return ""
	}
	for _, r := range rules {
		if (len(r.from) == 0 || selects(r.from, from)) && !selects(r.exceptFrom, from) &&
			selects(r.to, to) && !selects(r.exceptTo, to) {
			return r.id
		}
	}
	return ""
}

func checkClosures(files []source) []violation {
	production := map[string][]source{}
	for _, f := range files {
		if !f.isTest() {
			production[f.pkg()] = append(production[f.pkg()], f)
		}
	}
	var found []violation
	for _, r := range closureRules {
		for _, root := range r.roots {
			reached := map[string]bool{root: true}
			for queue := []string{root}; len(queue) > 0; queue = queue[1:] {
				for _, f := range production[queue[0]] {
					for _, imported := range f.imports {
						// The walk stops at a forbidden package: what that
						// package imports may well be allowed.
						if selects(r.forbidden, imported) {
							found = append(found, violation{r.id, f.file, imported, root})
							continue
						}
						if !reached[imported] {
							reached[imported] = true
							queue = append(queue, imported)
						}
					}
				}
			}
		}
	}
	return found
}

// missing returns the classified packages that have no file, except those not
// built yet: a stale entry would hide that a rename left a package without its
// rules.
func missing(files []source) []string {
	present := map[string]bool{}
	for _, f := range files {
		present[f.pkg()] = true
	}
	return slices.DeleteFunc(slices.Sorted(maps.Keys(packages)), func(pkg string) bool {
		return present[pkg] || slices.Contains(unbuilt, pkg)
	})
}
