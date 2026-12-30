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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/tailscale/hujson"
	"gopkg.in/yaml.v3"

	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/folder"
)

// A repo that uses a cloud describes it in .radius/clouds/<name>.yaml, so tools such as the Radius Canvas can offer
// it, and lists its Bicep extension in .radius/bicepconfig.json.
const (
	radiusDirName   = ".radius"
	cloudsDirName   = "clouds"
	bicepConfigName = "bicepconfig.json"
)

// findRadiusDir returns the .radius folder of the git repo that holds start: the nearest one on the way up to the
// repo's root, or else the root's, which may not exist yet. It returns false outside a git repo.
func findRadiusDir(start string) (string, bool) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", false
	}
	nearest := ""
	for {
		if nearest == "" {
			if info, err := os.Stat(filepath.Join(dir, radiusDirName)); err == nil && info.IsDir() {
				nearest = filepath.Join(dir, radiusDirName)
			}
		}
		// A worktree's .git is a file.
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			if nearest == "" {
				nearest = filepath.Join(dir, radiusDirName)
			}
			return nearest, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// acronyms are the words a label writes in capitals.
var acronyms = map[string]bool{"api": true, "id": true, "url": true, "uri": true, "json": true, "iam": true, "jwt": true, "oidc": true, "sqs": true, "http": true, "https": true}

// label turns a name such as secret_key or apiKeyAndQueues into words for a person: "Secret key", "API key and
// queues". cloud.yaml has no labels of its own.
func label(name string) string {
	words := []string{}
	word := []rune{}
	flush := func() {
		if len(word) > 0 {
			words = append(words, strings.ToLower(string(word)))
			word = word[:0]
		}
	}
	runes := []rune(name)
	for i, r := range runes {
		switch {
		case r == '_' || r == '-' || r == ' ':
			flush()
		case unicode.IsUpper(r) && i > 0 && !unicode.IsUpper(runes[i-1]):
			flush()
			word = append(word, r)
		default:
			word = append(word, r)
		}
	}
	flush()
	for i, w := range words {
		switch {
		case acronyms[w]:
			words[i] = strings.ToUpper(w)
		case i == 0:
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

// cloudFile is .radius/clouds/<name>.yaml: cloud.yaml's settings, without its specs, fixes, and tests, plus the
// plugin's image and installed types. It never holds a credential's values.
type cloudFile struct {
	Name        string       `yaml:"name"`
	DisplayName string       `yaml:"displayName"`
	Namespace   string       `yaml:"namespace"`
	Scope       []string     `yaml:"scope"`
	ConsoleURL  string       `yaml:"consoleURL,omitempty"`
	Image       string       `yaml:"image"`
	Types       []string     `yaml:"types"`
	Credentials []*yaml.Node `yaml:"credentials"`
}

// credentialNode returns a credential kind as in cloud.yaml, with a label for the kind and each field, and the fields
// that are secret.
func credentialNode(c auth.Credential) (*yaml.Node, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	node := &yaml.Node{}
	if err := yaml.Unmarshal(data, node); err != nil {
		return nil, err
	}
	node = node.Content[0]
	blockStyle(node)
	labels := &yaml.Node{Kind: yaml.MappingNode}
	for _, field := range c.Fields {
		labels.Content = append(labels.Content, scalar(field), scalar(label(field)))
	}
	secret := &yaml.Node{Kind: yaml.SequenceNode}
	for _, field := range c.Secret() {
		secret.Content = append(secret.Content, scalar(field))
	}
	node.Content = append(node.Content, scalar("label"), scalar(label(c.Kind)), scalar("labels"), labels, scalar("secret"), secret)
	return node, nil
}

func scalar(value string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: value} }

// blockStyle writes a node parsed from JSON in YAML's block style. A string that would read as something else, such
// as "true", keeps its quotes, because its tag stays a string.
func blockStyle(node *yaml.Node) {
	node.Style = 0
	for _, child := range node.Content {
		blockStyle(child)
	}
}

// writeCloudFile writes .radius/clouds/<name>.yaml in radiusDir, replacing an earlier one, and returns its path.
// source is the image as the person named it, for the file's first line.
func writeCloudFile(radiusDir string, def *folder.Plugin, byDigest string, source string) (string, error) {
	file := cloudFile{Name: def.Name, DisplayName: def.DisplayName, Namespace: def.Namespace, Scope: def.Scope, ConsoleURL: def.ConsoleURL, Image: byDigest, Types: []string{}}
	for _, t := range def.Types {
		file.Types = append(file.Types, t.TypeName)
	}
	slices.Sort(file.Types)
	for _, c := range def.Credentials {
		node, err := credentialNode(c)
		if err != nil {
			return "", err
		}
		file.Credentials = append(file.Credentials, node)
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "# Written by rad cloud install %s. Run it again to update this file. It never holds a credential.\n", source)
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(file); err != nil {
		return "", err
	}
	if err := encoder.Close(); err != nil {
		return "", err
	}
	path := filepath.Join(radiusDir, cloudsDirName, def.Name+".yaml")
	return path, writeRegularFile(path, buf.Bytes())
}

// writeRegularFile writes data to path through a file next to it, so a reader never sees half a file. It refuses a
// path that is a link or anything but a regular file, which could send the write outside the repo.
func writeRegularFile(path string, data []byte) error {
	mode := os.FileMode(0o644)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s isn't a regular file", path)
		}
		mode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// extensionReference returns how radiusDir's bicepconfig.json names the extension at target: a registry reference
// as it is, or a path relative to the folder. It returns "" for a file outside the folder, which a committed config
// must not point to.
func extensionReference(radiusDir string, target string) string {
	if strings.HasPrefix(target, "br:") || strings.HasPrefix(target, "br/") || strings.HasPrefix(target, "oci:") {
		return target
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(radiusDir, abs)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	return "./" + filepath.ToSlash(rel)
}

// newBicepConfig is the bicepconfig.json written where there is none. Tools that compile the app add the radius
// extension when the config doesn't name one.
const newBicepConfig = "{\n  \"experimentalFeaturesEnabled\": {\n    \"extensibility\": true\n  },\n  \"extensions\": {\n    %s: %s\n  }\n}\n"

// addExtension sets extensions.<name> to ref in the bicepconfig.json at path, keeping every other setting, comment,
// and the formatting. It creates the file when there is none. When the file can't be changed safely, it returns why,
// and leaves it alone.
func addExtension(path string, name string, ref string) error {
	before, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return writeRegularFile(path, fmt.Appendf(nil, newBicepConfig, []byte(hujson.String(name)), []byte(hujson.String(ref))))
	}
	if err != nil {
		return err
	}
	bom := []byte("\uFEFF")
	content, hadBOM := bytes.CutPrefix(before, bom)
	root, err := hujson.Parse(content)
	if err != nil {
		return fmt.Errorf("it can't be read as JSON with comments: %w", err)
	}
	top, ok := root.Value.(*hujson.Object)
	if !ok {
		return errors.New("it isn't a JSON object")
	}
	extensions, err := member(top, "extensions")
	if err != nil {
		return err
	}
	if extensions == nil {
		indent := memberIndent(top)
		value := hujson.Value{BeforeExtra: hujson.Extra(" "), Value: &hujson.Object{
			Members:    []hujson.ObjectMember{{Name: hujson.Value{BeforeExtra: hujson.Extra(indent + unit(indent)), Value: hujson.String(name)}, Value: hujson.Value{BeforeExtra: hujson.Extra(" "), Value: hujson.String(ref)}}},
			AfterExtra: hujson.Extra(indent),
		}}
		appendMember(top, "extensions", value)
	} else {
		object, ok := extensions.Value.(*hujson.Object)
		if !ok {
			return errors.New("its extensions isn't an object")
		}
		entry, err := member(object, name)
		if err != nil {
			return err
		}
		if entry == nil {
			appendMember(object, name, hujson.Value{BeforeExtra: hujson.Extra(" "), Value: hujson.String(ref)})
			if len(object.Members) == 1 && !bytes.Contains(object.AfterExtra, []byte("\n")) {
				outer := memberIndent(top)
				object.Members[0].Name.BeforeExtra = hujson.Extra(outer + unit(outer))
				object.AfterExtra = hujson.Extra(outer)
			}
		} else if literal, ok := entry.Value.(hujson.Literal); !ok || literal.Kind() != '"' {
			return fmt.Errorf("its extensions.%s isn't a string", name)
		} else {
			entry.Value = hujson.String(ref)
		}
	}
	after := root.Pack()
	if err := checkExtension(after, name, ref); err != nil {
		return err
	}
	if hadBOM {
		after = append(bom, after...)
	}
	return writeRegularFile(path, after)
}

// member returns the value of an object's member, or nil when it has none. A name used twice is an error, since
// which one counts depends on the reader.
func member(object *hujson.Object, name string) (*hujson.Value, error) {
	var found *hujson.Value
	for i := range object.Members {
		key, ok := object.Members[i].Name.Value.(hujson.Literal)
		if !ok || key.String() != name {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("it has %s twice", name)
		}
		found = &object.Members[i].Value
	}
	return found, nil
}

// memberIndent returns the line break and indentation before the object's members, such as "\n  ", from its last
// member. It is " " for an object on one line.
func memberIndent(object *hujson.Object) string {
	if len(object.Members) == 0 {
		return "\n  "
	}
	before := string(object.Members[len(object.Members)-1].Name.BeforeExtra)
	i := strings.LastIndex(before, "\n")
	if i < 0 {
		return " "
	}
	return "\n" + strings.TrimRight(before[i+1:], "\r\n")
}

// unit returns one level of indentation in the style of indent: a tab, or two spaces.
func unit(indent string) string {
	if strings.Contains(indent, "\t") {
		return "\t"
	}
	if !strings.Contains(indent, "\n") {
		return ""
	}
	return "  "
}

// appendMember adds a member after the object's last one, on a line of its own like the one before.
func appendMember(object *hujson.Object, name string, value hujson.Value) {
	indent := memberIndent(object)
	before := ""
	if len(object.Members) > 0 {
		last := &object.Members[len(object.Members)-1].Value
		// A trailing comma moves to the new last member.
		if last.AfterExtra != nil {
			value.AfterExtra = hujson.Extra{}
		}
		// Comments between the last member and the closing brace stay where they are, so one on the last member's
		// line stays on it, after the comma the new member adds. The new member goes after them.
		if i := bytes.LastIndexByte(object.AfterExtra, '\n'); i >= 0 && strings.Contains(indent, "\n") {
			before = string(object.AfterExtra[:i])
			object.AfterExtra = object.AfterExtra[i:]
		}
	}
	object.Members = append(object.Members, hujson.ObjectMember{Name: hujson.Value{BeforeExtra: hujson.Extra(before + indent), Value: hujson.String(name)}, Value: value})
}

// checkExtension checks that a changed bicepconfig.json still reads as JSON with comments, and names ref.
func checkExtension(data []byte, name string, ref string) error {
	standard, err := hujson.Standardize(bytes.Clone(data))
	if err != nil {
		return fmt.Errorf("the change wouldn't read as JSON: %w", err)
	}
	parsed := struct {
		Extensions map[string]any `json:"extensions"`
	}{}
	if err := json.Unmarshal(standard, &parsed); err != nil || parsed.Extensions[name] != ref {
		return errors.New("the change wouldn't name the extension")
	}
	return nil
}
