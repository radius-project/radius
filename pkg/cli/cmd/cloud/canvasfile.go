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
	"regexp"
	"slices"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/folder"
)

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

// cloudFile is a plugin cloud's description, which tools such as the Radius Canvas read to offer the cloud: cloud.yaml's
// settings without its specs, fixes, and tests, plus the plugin's image, the types it serves, and its recipe pack. It
// never holds a credential's values.
type cloudFile struct {
	Name        string       `yaml:"name"`
	DisplayName string       `yaml:"displayName"`
	Namespace   string       `yaml:"namespace"`
	Scope       []string     `yaml:"scope"`
	ConsoleURL  string       `yaml:"consoleURL,omitempty"`
	Image       string       `yaml:"image"`
	Types       []string     `yaml:"types"`
	Credentials []*yaml.Node `yaml:"credentials"`
	RecipePack  recipePack   `yaml:"recipePack"`

	// BicepExtension is where the Bicep extension of the cloud's types is, such as
	// br:ghcr.io/contoso/plugin-gcp/bicep:0.1.0.
	BicepExtension string `yaml:"bicepExtension,omitempty"`
}

// recipePack is where the cloud's recipe pack is: a Bicep file in a git repository, at a commit.
type recipePack struct {
	Repository string `yaml:"repository"`
	Path       string `yaml:"path"`
	Commit     string `yaml:"commit"`
}

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// parseRecipePack reads <repository>//<path>@<commit>, such as
// https://github.com/contoso/recipes//recipe-packs/gcp/gcp.bicep@<40 hex>.
func parseRecipePack(value string) (recipePack, error) {
	wrong := fmt.Errorf("--recipe-pack takes <repository>//<path>@<commit>, with the full 40-character commit, not %q", value)
	at := strings.LastIndex(value, "@")
	scheme := strings.Index(value, "://")
	if at < 0 || scheme < 0 || !commitPattern.MatchString(value[at+1:]) {
		return recipePack{}, wrong
	}
	where := value[:at]
	split := strings.Index(where[scheme+3:], "//")
	if split < 0 {
		return recipePack{}, wrong
	}
	split += scheme + 3
	return recipePack{Repository: where[:split], Path: where[split+2:], Commit: value[at+1:]}, nil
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

// writeCloudFile writes the cloud's description to path, replacing an earlier one. source is the image as the person
// named it, for the file's first line.
func writeCloudFile(path string, def *folder.Plugin, byDigest string, bicepExtension string, source string, pack recipePack) error {
	file := cloudFile{Name: def.Name, DisplayName: def.DisplayName, Namespace: def.Namespace, Scope: def.Scope, ConsoleURL: def.ConsoleURL, Image: byDigest, Types: []string{}, RecipePack: pack, BicepExtension: bicepExtension}
	for _, t := range def.Types {
		file.Types = append(file.Types, t.TypeName)
	}
	slices.Sort(file.Types)
	for _, c := range def.Credentials {
		node, err := credentialNode(c)
		if err != nil {
			return err
		}
		file.Credentials = append(file.Credentials, node)
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "# Written by rad cloud publish %s. Run it again to update this file. It never holds a credential.\n", source)
	if pack.Commit == "" {
		buf.WriteString("# Fill in recipePack: the git repository, the path of the recipe pack's Bicep file, and the commit.\n")
	}
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(file); err != nil {
		return err
	}
	if err := encoder.Close(); err != nil {
		return err
	}
	return writeRegularFile(path, buf.Bytes())
}

// writeRegularFile writes data to path through a file next to it, so a reader never sees half a file. It refuses a
// path that is a link or anything but a regular file.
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
