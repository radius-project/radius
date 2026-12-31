/*
Copyright 2026 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/plugin/spec"
)

// NewInitCommand creates rad cloud init.
func NewInitCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := &InitRunner{Output: factory.GetOutput()}
	cmd := &cobra.Command{
		Use:   "init <name>",
		Short: "Fill in a plugin's repo from the cloud's API specs",
		Long: `Fill in a plugin's repo from the cloud's API specs.

With --spec, rad cloud init downloads each spec into spec/, finds the resource types in it with their fields and API calls, and
lists them in cloud.yaml. It reads Google's Discovery format and OpenAPI 3. A type that doesn't fit the pattern Radius
supports is left out, and init says why.

Run it again to download the specs again and refresh the list of types. It keeps cloud.yaml's other settings, and
never changes fixes/ or tests/.

What's left for a person: checking how Radius signs in to the cloud (credentials in cloud.yaml), the field rules the
specs leave out (fixes/), and example requests and replies from the cloud's documentation (tests/). rad cloud publish
leaves out a type that has no test. You can write fixes/ and tests/ by hand.

--spec can also be a page that lists a cloud's APIs, such as https://www.scaleway.com/en/developers/api/, or Google's
API directory, https://www.googleapis.com/discovery/v1/apis. init then reads the specs it links to: on the same site
and under the same path, one page deep, or each API's preferred version in Google's directory. A spec that can't be
downloaded or read doesn't stop the others, and init names it.

Without --spec, init sets up the folder with no types, and prints how to add specs. Give it the links when you have
them; --spec works the same either way.

A new folder outside any git repo becomes a git repo of its own. With --org, init also creates it on GitHub as the
private repo <org>/plugin-<name>, commits what it wrote, and pushes, with your own gh sign-in and your git identity and
signing settings. It checks the sign-in, the organization, and that the repo doesn't exist yet before it writes anything.
It never creates a repo for a folder that already is a plugin's, or is in another repo. Without --org, nothing leaves
your machine: push the repo to your own account or your company's when you're ready.

init also writes a skill for AI agents, .agents/skills/finish-plugin, with an AGENTS.md that points to it for any agent
and a CLAUDE.md for Claude Code. It's optional: you start your AI agent yourself, it runs on your own plan with that
agent, and you review what it writes. Ask it "Add <the services you need> to the <cloud> plugin." to work only on
those, or "Finish the <cloud> plugin." for every type cloud.yaml lists. When the folder has no spec for a service you
name, the agent finds the cloud's official spec, shows you the link and why it chose it, and runs init again with
--spec. A service with no spec gets Go code. rad makes no AI calls, and no rad command starts an agent.`,
		Example: `
# Set up the AWS plugin's folder, and add the specs later, or have your AI agent find them
rad cloud init aws

# Also create the plugin's private repo, contoso/plugin-gcp, on GitHub
rad cloud init gcp --org contoso --spec 'https://storage.googleapis.com/$discovery/rest?version=v1'

# Read every API a cloud's API reference links to, from one link
rad cloud init scaleway --spec https://www.scaleway.com/en/developers/api/

# Add GCP Cloud Storage, Pub/Sub, and Cloud Run from Google's Discovery documents
rad cloud init gcp \
  --spec 'https://storage.googleapis.com/$discovery/rest?version=v1' \
  --spec 'https://pubsub.googleapis.com/$discovery/rest?version=v1' \
  --spec 'https://run.googleapis.com/$discovery/rest?version=v2'

# Download the specs again, and refresh the types
rad cloud init gcp`,
		Args: cobra.ExactArgs(1),
		RunE: framework.RunCommand(runner),
	}
	cmd.Flags().StringVar(&runner.Dir, "dir", "", "The plugin's repo. Default ./plugin-<name>.")
	cmd.Flags().StringArrayVar(&runner.Specs, "spec", nil, "The URL or file of an API spec, in Discovery or OpenAPI 3 format, or a page that links to specs. Repeat for more. Without it, init sets up the folder with no types.")
	cmd.Flags().StringVar(&runner.Namespace, "namespace", "", "The namespace of the cloud's types. Default the name in upper case.")
	cmd.Flags().StringVar(&runner.Org, "org", "", "Also create the plugin's repo on GitHub, as a private repo plugin-<name> in this organization or account, with your gh sign-in.")
	cmd.Flags().StringSliceVar(&runner.Scope, "scope", nil, "The scope segments after the plane, in order. Default: what most of the specs' resources share.")
	return cmd, runner
}

// InitRunner runs rad cloud init.
type InitRunner struct {
	Output output.Interface

	Name      string
	Dir       string
	Specs     []string
	Namespace string
	Scope     []string

	// Org is the GitHub account or organization that gets the plugin's private repo.
	Org string

	// newRepo is true when the folder isn't in a git repo yet, so init makes it one.
	newRepo bool
}

// Validate fills the defaults.
func (r *InitRunner) Validate(cmd *cobra.Command, args []string) error {
	r.Name = args[0]
	if r.Dir == "" {
		r.Dir = "plugin-" + r.Name
	}
	return nil
}

// leftOut is a type init leaves out.
type leftOut struct {
	Type, Resource, Reason string
}

// Run fills in the folder.
func (r *InitRunner) Run(ctx context.Context) error {
	if err := r.checkRepo(ctx); err != nil {
		return err
	}
	// A short name such as gcp or aws is an acronym: GCP. A longer one is a name: Scaleway.
	display := strings.ToUpper(r.Name)
	if len(r.Name) > 3 {
		display = strings.ToUpper(r.Name[:1]) + r.Name[1:]
	}
	c := &folder.Cloud{Name: r.Name, DisplayName: display, Namespace: display}
	isNew := true
	if existing, err := folder.Load(r.Dir); err == nil {
		c, isNew = existing.Cloud, false
	}
	if r.Namespace != "" {
		c.Namespace = r.Namespace
	}
	sources := []folder.Spec{}
	for _, s := range c.Specs {
		sources = append(sources, s)
	}
	for _, s := range r.Specs {
		if !slices.ContainsFunc(sources, func(e folder.Spec) bool { return e.URL == s }) {
			sources = append(sources, folder.Spec{URL: s})
		}
	}
	if len(sources) == 0 {
		return r.withoutSpecs(ctx, c, isNew)
	}
	if err := os.MkdirAll(filepath.Join(r.Dir, "spec"), 0o755); err != nil {
		return err
	}

	specs, docs, err := r.readSpecs(ctx, sources, c.PathDefaults)
	if err != nil {
		return err
	}
	c.Specs = specs
	if isNew || len(c.Credentials) == 0 {
		// The specs' security schemes say how to sign in, such as an API key in a header. Without one, a token.
		c.Credentials = nil
		for _, doc := range docs {
			for _, credential := range doc.Credentials {
				if !slices.ContainsFunc(c.Credentials, func(e auth.Credential) bool { return e.Kind == credential.Kind }) {
					c.Credentials = append(c.Credentials, credential)
				}
			}
		}
		if len(c.Credentials) == 0 {
			c.Credentials = []auth.Credential{{
				Kind: "accessToken", Description: "An OAuth 2.0 access token, which Radius sends as it is.", Fields: []string{"token"}, Auth: "staticToken",
			}}
		}
	}
	if len(r.Scope) > 0 {
		c.Scope = r.Scope
	} else if len(c.Scope) == 0 {
		c.Scope = spec.InferScope(docs)
	}
	if len(c.Scope) == 0 {
		return clierrors.Message("No resource in the specs has a scope, such as projects. Set one with --scope.")
	}

	// A person may rename a type in cloud.yaml, such as GCP.SQL/DatabaseInstance to GCP.SQL/Instance; keep it.
	// A type with a schema of its own, or one a person fixed, stays as it is.
	named, fixed := map[string]string{}, map[string]bool{}
	kept := []folder.TypeRef{}
	for _, t := range c.Types {
		named[t.Spec+"#"+t.Resource] = t.Type
		if t.Schema != "" || t.Fixed {
			kept, fixed[t.Spec+"#"+t.Resource] = append(kept, t), true
		}
	}
	c.Types = kept
	left := []leftOut{}
	seen := map[string]bool{}
	for _, t := range kept {
		seen[strings.ToLower(t.Type)] = true
	}
	calls := []string{}
	for i, doc := range docs {
		names := doc.Names(c.Namespace, c.Scope)
		for _, candidate := range doc.Candidates {
			if fixed[c.Specs[i].File+"#"+candidate.Resource] {
				continue
			}
			typeName := names[candidate.Resource]
			if name, ok := named[c.Specs[i].File+"#"+candidate.Resource]; ok {
				typeName = name
			}
			s, err := doc.Build(c.Namespace, candidate, c.Scope)
			if s != nil {
				s.TypeName = typeName
			}
			if err == nil && seen[strings.ToLower(typeName)] {
				err = fmt.Errorf("another resource in the specs has the same type name")
			}
			if err == nil {
				err = folder.Supported(c.Namespace, s)
			}
			if err != nil {
				left = append(left, leftOut{Type: typeName, Resource: candidate.Resource, Reason: err.Error()})
				continue
			}
			seen[strings.ToLower(typeName)] = true
			c.Types = append(c.Types, folder.TypeRef{Type: typeName, Spec: c.Specs[i].File, Resource: candidate.Resource})
			calls = append(calls, fmt.Sprintf("  %-40s %s", typeName, describeCalls(s)))
		}
	}

	if err := writeCloudYAML(filepath.Join(r.Dir, folder.FileName), c, left); err != nil {
		return err
	}
	if err := r.writeGuides(); err != nil {
		return err
	}

	loaded, err := folder.Load(r.Dir)
	if err != nil {
		return err
	}
	tests, err := loaded.Tests()
	if err != nil {
		return err
	}
	built, err := loaded.Build()
	if err != nil {
		return err
	}
	secrets := []string{}
	fields := 0
	for _, t := range built.Types {
		fields += len(t.Properties)
		for _, pointer := range folder.SecretSuspects(t) {
			secrets = append(secrets, t.TypeName+" "+strings.TrimPrefix(pointer, "/properties/"))
		}
	}
	untested := 0
	for _, t := range c.Types {
		if len(tests[strings.ToLower(t.Type)]) == 0 {
			untested++
		}
	}
	r.Output.LogInfo("\nWhat init worked out, all in %s:", filepath.Join(r.Dir, folder.FileName))
	r.Output.LogInfo("  Resource types: %d, with %d fields", len(built.Types), fields)
	r.Output.LogInfo("  API calls:      %s", summarizeCalls(built.Types))
	r.Output.LogInfo("  Where they go:  %s", summarizeScope(c.Scope))
	r.Output.LogInfo("  Sign-in:        %s", summarizeSignIn(c.Credentials))
	if len(secrets) == 0 {
		r.Output.LogInfo("  Secret fields:  none look secret")
	} else {
		r.Output.LogInfo("  Secret fields:  %d look secret and need a rule in fixes/: %s", len(secrets), strings.Join(secrets, ", "))
	}
	if len(left) > 0 {
		r.Output.LogInfo("  Left out:       %d resources Radius can't manage yet; cloud.yaml says why", len(left))
	}
	r.Output.LogInfo("\nTypes:")
	for _, line := range calls {
		r.Output.LogInfo("%s", line)
	}
	r.Output.LogInfo("\n%d types have no test yet, and rad cloud publish leaves out a type with no test.", untested)
	r.Output.LogInfo("Next: check how Radius signs in (credentials in cloud.yaml), add field rules to fixes/ and examples from the docs to tests/, then run rad cloud test --dir %s.", r.Dir)
	if err := r.setUpRepo(ctx, c.DisplayName); err != nil {
		return err
	}
	r.printPrompt(c)
	return nil
}

// withoutSpecs sets up a folder with no API specs: cloud.yaml with the cloud's name, the READMEs, and the skill,
// which finds the specs of the services the person names and runs init again with them.
func (r *InitRunner) withoutSpecs(ctx context.Context, c *folder.Cloud, isNew bool) error {
	if isNew {
		if err := os.MkdirAll(r.Dir, 0o755); err != nil {
			return err
		}
		c.Scope, c.Credentials, c.Specs = []string{}, []auth.Credential{}, []folder.Spec{}
		if err := writeCloudYAML(filepath.Join(r.Dir, folder.FileName), c, nil); err != nil {
			return err
		}
	}
	if err := r.writeGuides(); err != nil {
		return err
	}
	r.Output.LogInfo("Wrote %s with no API specs yet. Add the specs of the services you need, from the cloud's own site:\n\n  rad cloud init %s --dir %s --spec <URL or file> --spec <another>\n\nThen check how Radius signs in (credentials in cloud.yaml), add field rules to fixes/ and examples from the docs to tests/, and run rad cloud test --dir %s.",
		r.Dir, c.Name, r.Dir, r.Dir)
	if err := r.setUpRepo(ctx, c.DisplayName); err != nil {
		return err
	}
	r.printPrompt(c)
	return nil
}

// writeGuides writes the READMEs of fixes/ and tests/, unless they exist, and the skill.
func (r *InitRunner) writeGuides() error {
	for dir, readme := range map[string]string{"fixes": fixesReadme, "tests": testsReadme} {
		if err := os.MkdirAll(filepath.Join(r.Dir, dir), 0o755); err != nil {
			return err
		}
		path := filepath.Join(r.Dir, dir, "README.md")
		if _, err := os.Stat(path); os.IsNotExist(err) {
			if err := os.WriteFile(path, []byte(readme), 0o644); err != nil {
				return err
			}
		}
	}
	return writeSkill(r.Dir)
}

// printPrompt prints what to ask an AI agent, which finds any specs still missing and does the rest with the skill.
func (r *InitRunner) printPrompt(c *folder.Cloud) {
	r.Output.LogInfo("\nYou can do this by hand. Or, optionally, open the folder with your AI agent and ask for the services you need:\n\n  Add <the services you need> to the %[1]s plugin.\n\nor for every type cloud.yaml lists:\n\n  Finish the %[1]s plugin.\n\nThe agent follows the skill in %[2]s, which AGENTS.md points to. It runs on your own plan with that agent, and you review what it writes. rad makes no AI calls.", c.DisplayName, filepath.Join(r.Dir, filepath.Dir(skillPath)))
	r.Output.LogInfo("Then rad cloud publish builds the plugin's image and its Bicep extension, with the types that have a test, and rad cloud install runs it in Radius.")
}

// summarizeCalls says which calls the types have, such as "create, read, update and delete for each type".
func summarizeCalls(types []*rest.Schema) string {
	noUpdate, waits := 0, 0
	for _, t := range types {
		if t.API.Update.Method == "" {
			noUpdate++
		}
		if t.API.Operation == rest.OperationLongRunning {
			waits++
		}
	}
	out := "create, read, update and delete for each type"
	if noUpdate > 0 {
		out = fmt.Sprintf("create, read and delete for each type, and update for %d of them", len(types)-noUpdate)
	}
	if waits > 0 {
		out += fmt.Sprintf("; %d wait for a long-running operation", waits)
	}
	return out
}

// summarizeScope says where resources go, such as "a project and a region".
func summarizeScope(scope []string) string {
	words := []string{}
	for _, segment := range scope {
		words = append(words, "a "+strings.ToLower(label(strings.TrimSuffix(segment, "s"))))
	}
	if len(words) == 0 {
		return "nowhere yet: cloud.yaml has no scope"
	}
	if len(words) == 1 {
		return words[0]
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// summarizeSignIn says how Radius signs in, such as "an API key in the X-Auth-Token header".
func summarizeSignIn(credentials []auth.Credential) string {
	ways := []string{}
	for _, c := range credentials {
		switch {
		case c.Auth == "apiKey" && c.APIKey != nil:
			ways = append(ways, "an API key in the "+c.APIKey.Header+" header")
		case c.Auth == "jwtBearer":
			ways = append(ways, "a service account key, which Radius turns into a token")
		default:
			ways = append(ways, "an access token")
		}
	}
	return strings.Join(slices.Compact(ways), ", or ")
}

// describeCalls summarizes a type's calls, such as POST, GET/PATCH/DELETE, long-running. cloud.yaml's spec has the
// paths.
func describeCalls(s *rest.Schema) string {
	a := s.API
	methods := "GET"
	if a.Update.Method != "" {
		methods += "/" + a.Update.Method
	}
	out := fmt.Sprintf("%s, %s/DELETE", a.Create.Method, methods)
	if a.Operation == rest.OperationLongRunning {
		out += ", long-running"
	}
	if s.ServerAssignedName && a.Find != nil {
		out += ", the cloud picks the identifier"
		if a.Find.Field != "" {
			out += fmt.Sprintf(" (a create whose reply is lost is found by %s)", a.Find.Field)
		}
	}
	return out
}

func scopePattern(scope []string) string {
	parts := []string{}
	for _, s := range scope {
		parts = append(parts, s+"/{"+strings.TrimSuffix(s, "s")+"}")
	}
	return strings.Join(parts, "/")
}

// yamlString returns s, quoted when YAML would read it as something else, such as a path with braces.
func yamlString(s string) string {
	if strings.ContainsAny(s, "{}[],:#&*!|>'\"%@`") {
		return strconv.Quote(s)
	}
	return s
}

// fetch reads a spec from a URL or a file. With no URL, it reads the file already in the folder.
func fetch(ctx context.Context, source, dir, file string) ([]byte, error) {
	switch {
	case source == "":
		// A spec that is written in the repo, not downloaded.
		return os.ReadFile(filepath.Join(dir, file))
	case strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://"):
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		// Some sites' CDNs refuse requests for a while, or ask for a browser check now and then, so download tries
		// again for about half a minute, waiting longer each time.
		var last error
		for attempt := range 5 {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return nil, fmt.Errorf("%w. Download it another way, such as with a browser, and pass the file to --spec", last)
				case <-time.After(time.Duration(1<<attempt) * time.Second):
				}
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("User-Agent", "rad")
			// Each attempt uses a new connection, because a CDN may keep refusing one it flagged.
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.DisableKeepAlives = true
			resp, err := (&http.Client{Transport: transport}).Do(req)
			if err != nil {
				last = err
				continue
			}
			data, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			switch {
			case resp.StatusCode == http.StatusOK && err == nil:
				return data, nil
			case resp.StatusCode == http.StatusForbidden && browserCheck(resp, data):
				// Some CDNs check Go's TLS client but let curl through, so try curl, once, when it is installed. If
				// the site refuses curl too, stop: only the person can download the file.
				if data, err := curlGet(ctx, source); err == nil {
					return data, nil
				}
				return nil, fmt.Errorf("%s asks for a browser check, which rad can't pass. Download it with a browser, and pass the file to --spec", source)
			case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
				last = fmt.Errorf("%s answered %d", source, resp.StatusCode)
			default:
				return nil, fmt.Errorf("%s answered %d", source, resp.StatusCode)
			}
		}
		return nil, fmt.Errorf("%w. Run rad cloud init again later, or download it another way, such as with a browser, and pass the file to --spec", last)
	case source != "":
		return os.ReadFile(source)
	default:
		return os.ReadFile(filepath.Join(dir, file))
	}
}

// curlGet downloads source with curl, if curl is installed.
func curlGet(ctx context.Context, source string) ([]byte, error) {
	path, err := exec.LookPath("curl")
	if err != nil {
		return nil, err
	}
	return exec.CommandContext(ctx, path, "--silent", "--show-error", "--fail", "--location", "--max-time", "60", source).Output()
}

// browserCheck reports whether a refusal is a CDN's page that checks for a browser, such as one that runs a script.
func browserCheck(resp *http.Response, body []byte) bool {
	if strings.EqualFold(resp.Header.Get("Cdn-Challenge"), "true") || resp.Header.Get("Cf-Mitigated") == "challenge" {
		return true
	}
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") && bytes.Contains(bytes.ToLower(body), []byte("<script"))
}

var nonName = regexp.MustCompile(`[^a-z0-9]+`)

// specFileName names a spec's file, such as storage-v1.json for a Discovery document.
func specFileName(data []byte, doc *spec.Document) string {
	head := struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}{}
	_ = json.Unmarshal(data, &head)
	ext := ".json"
	if !json.Valid(data) {
		ext = ".yaml"
	}
	if head.Name != "" && head.Version != "" && doc.Format == "discovery" {
		return nonName.ReplaceAllString(strings.ToLower(head.Name+"-"+head.Version), "-") + ext
	}
	return strings.Trim(nonName.ReplaceAllString(strings.ToLower(doc.Service), "-"), "-") + ext
}

// writeCloudYAML writes cloud.yaml with its sections in order, and the types left out as comments.
func writeCloudYAML(path string, c *folder.Cloud, left []leftOut) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, "# The %s plugin. rad cloud init wrote the specs and types sections from the API specs; run it\n", c.DisplayName)
	b.WriteString("# again to refresh them. It keeps the other settings.\n")
	if len(c.Specs) == 0 {
		fmt.Fprintf(&b, "# It has no specs yet: rad cloud init %s --dir <this folder> --spec <URL or file> adds them.\n", c.Name)
	}
	b.WriteString("\n")
	section := func(comment string, key string, value any) error {
		if comment != "" {
			b.WriteString(comment)
		}
		data, err := yaml.Marshal(map[string]any{key: value})
		if err != nil {
			return err
		}
		b.Write(data)
		return nil
	}
	steps := []struct {
		comment string
		key     string
		value   any
		skip    bool
	}{
		{"", "name", c.Name, false},
		{"", "displayName", c.DisplayName, false},
		{"# Every type's name starts with it, such as " + c.Namespace + ".Storage/Bucket.\n", "namespace", c.Namespace, false},
		{"# The scope segments after /planes/" + c.Name + "/{planeName}, in order.\n", "scope", c.Scope, false},
		{"# Path parameters a template may set itself, and what they are when it doesn't.\n", "pathDefaults", c.PathDefaults, len(c.PathDefaults) == 0},
		{"", "consoleURL", c.ConsoleURL, c.ConsoleURL == ""},
		{"\n# How Radius signs in. Each credential kind's auth block turns a registered credential into the header a call\n# sends: jwtBearer (a service account key, RFC 7523), staticToken, or apiKey (a key in a named header). fields\n# are what the person registers. For an API whose Go code signs each request itself, send lists the fields\n# Radius passes the plugin, such as send: [access_key, secret_key], which the code reads with\n# rest.CredentialField. Every field is secret, so a form masks it, unless notSecret lists it, such as\n# notSecret: [access_key] for an ID that isn't secret.\n", "credentials", c.Credentials, false},
		{"\n# How a Terraform Recipe configures the cloud's Terraform provider, with {scope.<segment>} and {credential.<field>}.\n", "terraform", c.Terraform, c.Terraform == nil},
		{"\n", "specs", c.Specs, false},
	}
	for _, s := range steps {
		if s.skip {
			continue
		}
		if err := section(s.comment, s.key, s.value); err != nil {
			return err
		}
	}
	b.WriteString("\n# The types to include. Delete a line to leave a type out.\ntypes:\n")
	for _, t := range c.Types {
		switch {
		case t.Schema != "":
			fmt.Fprintf(&b, "  - {type: %s, schema: %s}\n", t.Type, t.Schema)
		case t.Fixed:
			fmt.Fprintf(&b, "  - {type: %s, spec: %s, resource: %s, fixed: true}\n", t.Type, t.Spec, yamlString(t.Resource))
		default:
			fmt.Fprintf(&b, "  - {type: %s, spec: %s, resource: %s}\n", t.Type, t.Spec, yamlString(t.Resource))
		}
	}
	if len(left) > 0 {
		b.WriteString("\n# Left out, because Radius doesn't support them yet:\n")
		for _, l := range left {
			fmt.Fprintf(&b, "#   %s (%s): %s\n", l.Type, l.Resource, l.Reason)
		}
	}
	return os.WriteFile(path, b.Bytes(), 0o644)
}

const fixesReadme = `# Fixes

One file per type, named after the type, such as gcp-widgets-widget.yaml for GCP.Widgets/Widget. Each says what the
specs leave out or get wrong, with a link to the documentation that says so. The example is a made-up type:

` + "```yaml" + `
readOnlyProperties:
  - path: /properties/revision
    source: "https://docs.example.com/widgets/reference#Widget (revision: Output only.)"
createOnlyProperties:
  - path: /properties/region
    source: "https://docs.example.com/widgets/create (The region can't be changed after the widget is created.)"
propertyTransform:
  /properties/color: $lowercase(color)
autoIncreasedProperties:
  - path: /properties/capacity
    source: "https://docs.example.com/widgets/capacity (Widgets add capacity automatically.)"
notSecretProperties:
  - path: /properties/passwordVault
    source: "https://docs.example.com/widgets/reference#Widget (passwordVault: The name of the vault that holds the password.)"
# https://docs.example.com/widgets/delete (A widget can't be deleted until its contract ends.)
permanent: The cloud keeps a widget until its contract ends.
# Only Radius reads these properties. The template sets one to ask for something risky.
# https://docs.example.com/widgets/delete (force: Delete the widget even when it is in use.)
properties:
  forceDelete: {type: boolean, description: "Delete the widget even when it is in use. Default false."}
radiusOnlyProperties: [/properties/forceDelete]
metadata:
  identityScope: project
api:
  waitAfterCreate: 60s
  delete: {query: {force: "{forceDelete}"}}
  update:
    # https://docs.example.com/widgets/update (Fields in the request body are merged into the widget.)
    mask: none
    alone: [firmware]
  busy:
    - {status: 409, reason: widgetBusy}
` + "```" + `

Lists add to what the spec gives, and removeReadOnlyProperties, removeCreateOnlyProperties, and removeRequired take
entries away. The api block is merged field by field. Every other field replaces the spec's.

Radius works these out from the spec, so they need no fix unless it gets one wrong: a path's parents, field masks, calls
that change one field, secrets such as passwords, optional names, and resources that a read shows as deleted. Without a
field mask, an update sends each changed top-level field whole (api.update.mask: fields), unless the spec says it takes
a JSON merge patch (none); rad cloud test lists what it can't tell, such as a field that may be a secret. A type that
needs calls in an order, or conditions, gets Go code in code/ instead of more settings.
`

const testsReadme = `# Tests

Requests and replies, one scenario per file: recordings of the real cloud, or examples copied from its documentation.
To record one, write a file with only its type and steps, and run it against your own account. It costs what the
resources cost, and deletes them at the end:

    RADIUS_CLOUD_TOKEN_COMMAND="<a command that prints a token>" rad cloud test --live --save --scope <scope> tests/<file>

A type whose Go code signs each request with the credential's fields needs a real credential instead:

    rad cloud test --live --save --scope <scope> --credential-kind <kind> --credential-file <field>=<path> tests/<file>

rad cloud test deploys and deletes through Radius, and a fake answers each call with the next reply. A call the test
doesn't list fails it. rad cloud publish leaves out a type with no test.

Never write an example from this folder's own files: a test then checks the plugin against itself.

The example is a made-up type:

` + "```yaml" + `
type: GCP.Widgets/Widget
sources:
  - https://docs.example.com/widgets/create
scope: {projects: my-project, locations: us-central1}
vars: {widget: my-widget}
steps:
  - deploy: {name: "${widget}", color: blue}
    calls:
      - request: {method: GET, url: "https://widgets.example.com/v1/projects/${project}/widgets/${widget}"}
        reply: {status: 404, body: {error: {code: 404, message: Widget not found.}}}
      - request:
          method: POST
          url: https://widgets.example.com/v1/projects/${project}/widgets?widgetId=${widget}
          body: {color: blue}
        reply: {status: 200, body: {name: "${widget}", color: blue, revision: "1"}}
      - request: {method: GET, url: "https://widgets.example.com/v1/projects/${project}/widgets/${widget}"}
        reply: {status: 200, body: {name: "${widget}", color: blue, revision: "1"}}
  - delete: true
    calls:
      - ...
` + "```" + `

` + "`${name}`" + ` in a request matches any value, and a reply uses the value it matched. Scope values are variables too,
by their singular segment, such as ` + "`${project}`" + `. A request that repeats the last one, such as a poll, gets the same
reply. A step with ` + "`fails: <text>`" + ` must fail with that text, and ` + "`want:`" + ` lists properties the resource must have
after a deploy. A request body lists the fields it must have; a field set to null must be absent.

For an API that isn't JSON, such as one that answers in XML, a request's ` + "`text:`" + ` is its body as it is, and a reply's
` + "`text:`" + ` is the body the fake sends, instead of ` + "`body:`" + `. ` + "`headers:`" + ` on a request lists headers the call must
have, such as one that names the action; on a reply, the headers the fake sends, such as Content-Type or an ETag.
`
