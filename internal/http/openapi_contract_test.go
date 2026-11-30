package http

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"

	"finnri/internal/config"
)

var openAPIPathParamPattern = regexp.MustCompile(`\{([^}/]+)\}`)

var openAPIHTTPMethods = map[string]string{
	"delete": "DELETE",
	"get":    "GET",
	"patch":  "PATCH",
	"post":   "POST",
	"put":    "PUT",
}

type openAPIDocument struct {
	Paths map[string]map[string]yaml.Node `yaml:"paths"`
}

func TestOpenAPIOperationsAreRegisteredRoutes(t *testing.T) {
	doc := readOpenAPIDocument(t)
	registered := registeredRouteSet(t)

	var missing []string
	for path, operations := range doc.Paths {
		for method := range operations {
			registeredMethod, ok := openAPIHTTPMethods[strings.ToLower(method)]
			if !ok {
				continue
			}

			route := registeredMethod + " " + openAPIPathToGin(path)
			if !registered[route] {
				missing = append(missing, route)
			}
		}
	}

	if len(missing) > 0 {
		sort.Strings(missing)
		t.Fatalf("OpenAPI documents routes that are not registered:\n%s", strings.Join(missing, "\n"))
	}
}

// undocumentedV1Routes are the registered /v1 routes that openapi.yaml does
// not describe yet (QA-8, listed 2026-11-30). The list exists so the reverse
// check below can pass today and still fail for any NEW undocumented route.
// It should only ever shrink: document a route in openapi.yaml and delete its
// line here (the test fails on a line that is no longer needed). Do not add to
// it to make a new route pass — document the new route instead.
var undocumentedV1Routes = map[string]bool{
	// Sign-in and account. Public auth flows plus the profile update.
	"POST /v1/auth/google":     true,
	"POST /v1/auth/guest":      true,
	"POST /v1/auth/identify":   true,
	"POST /v1/auth/login":      true,
	"POST /v1/auth/otp/send":   true,
	"POST /v1/auth/otp/verify": true,
	"POST /v1/auth/pin/reset":  true,
	"POST /v1/auth/register":   true,
	"PUT /v1/user":             true,

	// Billing: plans, Razorpay checkout and its webhook, payment history.
	"GET /v1/billing/checkout/:order_id":      true,
	"GET /v1/billing/payments":                true,
	"GET /v1/billing/plans":                   true,
	"GET /v1/billing/status":                  true,
	"POST /v1/billing/checkout":               true,
	"POST /v1/billing/lifetime-quote/request": true,
	"POST /v1/billing/webhook":                true,

	// AI credits and usage history.
	"GET /v1/ai/credits": true,
	"GET /v1/ai/usage":   true,

	// Admin console (web dashboard only, behind the admin check).
	"GET /v1/admin/audience":                          true,
	"GET /v1/admin/card-products":                     true,
	"GET /v1/admin/feedback/:id/attachments/:index":   true,
	"GET /v1/admin/trials":                            true,
	"PATCH /v1/admin/users/:id/test":                  true,
	"POST /v1/admin/card-products":                    true,
	"POST /v1/admin/gifts/bulk":                       true,
	"POST /v1/admin/users/:id/passes":                 true,
	"POST /v1/admin/users/:id/passes/:pass_id/revoke": true,
	"PUT /v1/admin/card-products/:id":                 true,

	// Splits: activity feed, bill lookup, group invites and leaving.
	"DELETE /v1/split/groups/:id/invites/:invite_id": true,
	"GET /v1/split/activity":                         true,
	"GET /v1/split/bills/by-entry/:entry_id":         true,
	"GET /v1/split/groups/:id/invites":               true,
	"GET /v1/split/invites/:token":                   true,
	"POST /v1/split/groups/:id/invite-link":          true,
	"POST /v1/split/groups/:id/invites":              true,
	"POST /v1/split/groups/:id/leave":                true,
	"POST /v1/split/invites/:token/accept":           true,

	// Subscriptions and autopay occurrences.
	"GET /v1/subscription-occurrences":              true,
	"POST /v1/subscription-occurrences/:id/confirm": true,
	"POST /v1/subscription-occurrences/:id/revert":  true,
	"POST /v1/subscriptions/sync":                   true,

	// Quick prompts (saved one-tap entries).
	"DELETE /v1/quick-prompts/:id": true,
	"GET /v1/quick-prompts":        true,
	"POST /v1/quick-prompts":       true,
	"PUT /v1/quick-prompts/:id":    true,

	// Everything else: account categories, statements, uploads, push devices,
	// feedback.
	"DELETE /v1/push-devices":         true,
	"GET /v1/accounts/:id/categories": true,
	"GET /v1/uploads/:name/url":       true,
	"PATCH /v1/statements/:id":        true,
	"POST /v1/feedback":               true,
	"POST /v1/push-devices":           true,
}

// The reverse of TestOpenAPIOperationsAreRegisteredRoutes (QA-8): every route
// the server registers under /v1 must be in openapi.yaml or on the exemption
// list above, and every exemption must still be needed.
func TestRegisteredV1RoutesAreDocumented(t *testing.T) {
	doc := readOpenAPIDocument(t)
	documented := map[string]bool{}
	for path, operations := range doc.Paths {
		for method := range operations {
			if registeredMethod, ok := openAPIHTTPMethods[strings.ToLower(method)]; ok {
				documented[registeredMethod+" "+openAPIPathToGin(path)] = true
			}
		}
	}
	registered := registeredRouteSet(t)

	var undocumented []string
	for route := range registered {
		path := strings.SplitN(route, " ", 2)[1]
		if path != "/v1" && !strings.HasPrefix(path, "/v1/") {
			continue
		}
		if !documented[route] && !undocumentedV1Routes[route] {
			undocumented = append(undocumented, route)
		}
	}

	var stale []string
	for route := range undocumentedV1Routes {
		switch {
		case documented[route]:
			stale = append(stale, route+" (now in openapi.yaml)")
		case !registered[route]:
			stale = append(stale, route+" (no longer registered)")
		}
	}

	if len(undocumented) > 0 {
		sort.Strings(undocumented)
		t.Errorf("registered /v1 routes missing from openapi.yaml — document them:\n%s", strings.Join(undocumented, "\n"))
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		t.Errorf("remove these lines from undocumentedV1Routes:\n%s", strings.Join(stale, "\n"))
	}
}

func TestOpenAPILocalSchemaRefsResolveToValidJSON(t *testing.T) {
	root := projectRoot(t)
	node := readOpenAPINode(t)
	refs := collectLocalRefs(&node)

	if len(refs) == 0 {
		t.Fatal("OpenAPI document does not include any local schema refs")
	}

	for _, ref := range refs {
		path := filepath.Clean(filepath.Join(root, ref))
		if !strings.HasPrefix(path, root+string(os.PathSeparator)) {
			t.Fatalf("local schema ref escapes project root: %s", ref)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("local schema ref %s could not be read: %v", ref, err)
		}
		if !json.Valid(data) {
			t.Fatalf("local schema ref %s is not valid JSON", ref)
		}
	}
}

func readOpenAPIDocument(t *testing.T) openAPIDocument {
	t.Helper()

	var doc openAPIDocument
	data := readOpenAPIYAML(t)
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}
	if len(doc.Paths) == 0 {
		t.Fatal("openapi.yaml does not define any paths")
	}
	return doc
}

func readOpenAPINode(t *testing.T) yaml.Node {
	t.Helper()

	var node yaml.Node
	data := readOpenAPIYAML(t)
	if err := yaml.Unmarshal(data, &node); err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}
	return node
}

func readOpenAPIYAML(t *testing.T) []byte {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(projectRoot(t), "openapi.yaml"))
	if err != nil {
		t.Fatalf("failed to read openapi.yaml: %v", err)
	}
	return data
}

func registeredRouteSet(t *testing.T) map[string]bool {
	t.Helper()

	root := projectRoot(t)
	previous, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get working directory: %v", err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatalf("failed to change working directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(previous); err != nil {
			t.Fatalf("failed to restore working directory: %v", err)
		}
	})

	gin.SetMode(gin.TestMode)
	router := NewServer(&config.Config{
		AllowOrigins:       "http://localhost:8081",
		TZDefault:          "Asia/Kolkata",
		OpenAIBaseURL:      "http://127.0.0.1",
		OpenAILlmModel:     "test-llm",
		OpenAIWhisper:      "test-whisper",
		OpenAIMaxTokens:    128,
		ReqTimeoutSec:      1,
		RateLimitRPS:       1000,
		RateLimitBurst:     1000,
		MaxJSONKB:          64,
		MaxUploadMB:        1,
		MaxTranscriptChars: 1000,
	})

	routes := map[string]bool{}
	for _, route := range router.Routes() {
		routes[route.Method+" "+route.Path] = true
	}
	return routes
}

func openAPIPathToGin(path string) string {
	return openAPIPathParamPattern.ReplaceAllString(path, ":$1")
}

func collectLocalRefs(node *yaml.Node) []string {
	refs := map[string]bool{}
	collectLocalRefsInto(node, refs)

	out := make([]string, 0, len(refs))
	for ref := range refs {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

func collectLocalRefsInto(node *yaml.Node, refs map[string]bool) {
	if node == nil {
		return
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			value := node.Content[i+1]
			if key.Value == "$ref" && value.Kind == yaml.ScalarNode && strings.HasPrefix(value.Value, ".") {
				refs[value.Value] = true
			}
		}
	}
	for _, child := range node.Content {
		collectLocalRefsInto(child, refs)
	}
}

func projectRoot(t *testing.T) string {
	t.Helper()

	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to resolve test file path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(filename), "../.."))
}
