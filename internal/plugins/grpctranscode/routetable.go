package grpctranscode

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// routeEntry maps an HTTP verb+path to a gRPC method.
type routeEntry struct {
	httpMethod string // GET, POST, PUT, DELETE, PATCH
	pathRegex  *regexp.Regexp
	pathTpl    string // original template for logging
	varNames   []string
	grpcMethod string // e.g. "/pkg.Service/Method"
	inputDesc  protoreflect.MessageDescriptor
	outputDesc protoreflect.MessageDescriptor
	bodyField  string // "*" = entire body, "" = no body, else field name
	backend    *backendConn
}

// routeTable holds all discovered routes and supports concurrent reads while
// individual backends are (re)discovered. Routes are kept per backend so each
// backend's discovery can update its own routes independently — backends become
// ready at different times (sidecar cold start), and refresh re-discovers them
// on their own schedule.
type routeTable struct {
	mu        sync.RWMutex
	byBackend map[*backendConn][]routeEntry
	flat      []routeEntry // rebuilt from byBackend on every change
}

func newRouteTable() *routeTable {
	return &routeTable{byBackend: map[*backendConn][]routeEntry{}}
}

// match finds the most specific route matching the given HTTP method and path.
// Returns the matched entry and a map of path variable bindings, or nil.
func (rt *routeTable) match(method, path string) (*routeEntry, map[string]string) {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	for i := range rt.flat {
		e := &rt.flat[i]
		if e.httpMethod != method {
			continue
		}
		matches := e.pathRegex.FindStringSubmatch(path)
		if matches == nil {
			continue
		}
		vars := make(map[string]string, len(e.varNames))
		for j, name := range e.varNames {
			vars[name] = matches[j+1]
		}
		return e, vars
	}
	return nil, nil
}

// setBackendRoutes atomically replaces the routes contributed by one backend
// and rebuilds the flattened lookup slice.
func (rt *routeTable) setBackendRoutes(bc *backendConn, entries []routeEntry) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.byBackend[bc] = entries
	var flat []routeEntry
	for _, es := range rt.byBackend {
		flat = append(flat, es...)
	}
	// Descriptors come from maps, so without an order the winner between
	// overlapping templates would change from one start to the next.
	sort.SliceStable(flat, func(i, j int) bool {
		a, b := flat[i].specificity(), flat[j].specificity()
		if a != b {
			return a < b
		}
		if flat[i].grpcMethod != flat[j].grpcMethod {
			return flat[i].grpcMethod < flat[j].grpcMethod
		}
		return flat[i].backend.address < flat[j].backend.address
	})
	rt.flat = flat
}

// routeCount returns the number of registered routes.
func (rt *routeTable) routeCount() int {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return len(rt.flat)
}

// buildConventionRoute creates a POST route for convention mode:
// POST /[baseURL/]<package>.<Service>/<Method>
func buildConventionRoute(
	baseURL string,
	fullMethod string, // e.g. "pkg.Service/Method"
	inputDesc, outputDesc protoreflect.MessageDescriptor,
	backend *backendConn,
) routeEntry {
	path := "/" + fullMethod
	if baseURL != "" {
		path = "/" + strings.Trim(baseURL, "/") + path
	}
	return routeEntry{
		httpMethod: "POST",
		pathRegex:  regexp.MustCompile("^" + regexp.QuoteMeta(path) + "$"),
		pathTpl:    path,
		grpcMethod: "/" + fullMethod,
		inputDesc:  inputDesc,
		outputDesc: outputDesc,
		bodyField:  "*",
		backend:    backend,
	}
}

// buildAnnotationRoute creates a route from a google.api.http annotation.
func buildAnnotationRoute(
	baseURL string,
	httpMethod string,
	pathTemplate string, // e.g. "/v1/messages/{name}"
	bodyField string,
	fullMethod string,
	inputDesc, outputDesc protoreflect.MessageDescriptor,
	backend *backendConn,
) (routeEntry, error) {
	if baseURL != "" {
		pathTemplate = "/" + strings.Trim(baseURL, "/") + pathTemplate
	}

	pattern, varNames, err := compilePathTemplate(pathTemplate)
	if err != nil {
		return routeEntry{}, fmt.Errorf("invalid path template %q: %w", pathTemplate, err)
	}

	return routeEntry{
		httpMethod: httpMethod,
		pathRegex:  pattern,
		pathTpl:    pathTemplate,
		varNames:   varNames,
		grpcMethod: "/" + fullMethod,
		inputDesc:  inputDesc,
		outputDesc: outputDesc,
		bodyField:  bodyField,
		backend:    backend,
	}, nil
}

// templateVar matches one {var} or {var=pattern} in a path template.
var templateVar = regexp.MustCompile(`\{([^}=]+)(?:=([^}]*))?\}`)

// compilePathTemplate converts a google.api.http path template like
// "/v1/messages/{name}" into a regex and extracts variable names. Supports
// {var}, {var=*}, {var=**} and {var=shelves/*}; everything else is literal.
func compilePathTemplate(tpl string) (*regexp.Regexp, []string, error) {
	var varNames []string
	var pattern strings.Builder
	pattern.WriteString("^")
	pos := 0
	for _, m := range templateVar.FindAllStringSubmatchIndex(tpl, -1) {
		pattern.WriteString(wildcardRegex(tpl[pos:m[0]]))
		varNames = append(varNames, tpl[m[2]:m[3]])
		sub := "*"
		if m[4] >= 0 {
			sub = tpl[m[4]:m[5]]
		}
		pattern.WriteString("(" + wildcardRegex(sub) + ")")
		pos = m[1]
	}
	pattern.WriteString(wildcardRegex(tpl[pos:]) + "$")
	compiled, err := regexp.Compile(pattern.String())
	if err != nil {
		return nil, nil, err
	}
	return compiled, varNames, nil
}

// wildcardRegex quotes literal text and expands the template wildcards * and **.
func wildcardRegex(s string) string {
	s = regexp.QuoteMeta(s)
	s = strings.ReplaceAll(s, `\*\*`, ".+")
	return strings.ReplaceAll(s, `\*`, "[^/]+")
}

// specificity is a sort key that puts the more specific template first: literal
// text before a one-segment variable, that before a multi-segment one, and a
// longer template before its own prefix ("/v1/{id}:cancel" before "/v1/{id}").
func (e *routeEntry) specificity() string {
	key := templateVar.ReplaceAllStringFunc(e.pathTpl, func(v string) string {
		if strings.Contains(v, "**") {
			return "\xfe"
		}
		return "\xfd"
	})
	return key + "\xff"
}
