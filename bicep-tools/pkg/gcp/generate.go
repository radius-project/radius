package gcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Config lists the GCP types to generate. It lives in resources.yaml at the root
// of the generator's directory.
type Config struct {
	// MagicModulesCommit is the GoogleCloudPlatform/magic-modules commit that the
	// vendored definitions come from.
	MagicModulesCommit string `yaml:"magicModulesCommit"`
	// APIVersion is the Radius API version of every generated type.
	APIVersion string `yaml:"apiVersion"`
	// ExtensionVersion is the version recorded in the Bicep extension's index.
	ExtensionVersion string `yaml:"extensionVersion"`
	// Services maps a Magic Modules product directory to the service name in
	// Bicep type names, for products whose own name differs.
	Services map[string]string `yaml:"services"`
	// Resources lists the types as <product>/<Resource>, the path of their
	// definition under _vendor/mmv1/products.
	Resources []string `yaml:"resources"`
}

// Override adjusts a Magic Modules definition that doesn't describe the REST
// API on its own, such as one with handwritten behavior. Overrides live in
// overrides/<product>/<Resource>.yaml.
type Override struct {
	// Resource replaces top-level fields of the definition, such as self_link.
	Resource map[string]any `yaml:"resource"`
	// ExcludeProperties leaves out properties, as dot-separated paths of property names.
	ExcludeProperties []string `yaml:"excludeProperties"`
	// Properties sets lifecycle fields of properties, keyed by dot-separated path.
	Properties map[string]PropertyOverride `yaml:"properties"`
}

// PropertyOverride sets the fields of a property that are given.
type PropertyOverride struct {
	Required  *bool `yaml:"required"`
	Immutable *bool `yaml:"immutable"`
	Output    *bool `yaml:"output"`
	Sensitive *bool `yaml:"sensitive"`
}

func (o PropertyOverride) apply(p *Property) {
	for _, field := range []struct {
		value  *bool
		target *bool
	}{{o.Required, &p.Required}, {o.Immutable, &p.Immutable}, {o.Output, &p.Output}, {o.Sensitive, &p.Sensitive}} {
		if field.value != nil {
			*field.target = *field.value
		}
	}
}

// Layout of the generator's directory.
const (
	configFile    = "resources.yaml"
	mmv1Dir       = "_vendor/mmv1/products"
	overridesDir  = "overrides"
	schemasDir    = "generated/schemas"
	bicepDir      = "generated/bicep"
	rawGitHubBase = "https://raw.githubusercontent.com/GoogleCloudPlatform/magic-modules"
)

// LoadConfig reads resources.yaml from dir.
func LoadConfig(dir string) (*Config, error) {
	data, err := os.ReadFile(filepath.Join(dir, configFile))
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", configFile, err)
	}
	if c.MagicModulesCommit == "" || c.APIVersion == "" || c.ExtensionVersion == "" {
		return nil, fmt.Errorf("%s must set magicModulesCommit, apiVersion and extensionVersion", configFile)
	}
	return &c, nil
}

// Fetch downloads the definitions that the config lists, at its pinned commit,
// into dir/_vendor/mmv1/products.
func Fetch(dir string, c *Config) error {
	files := map[string]bool{}
	for _, r := range c.Resources {
		product, _, err := splitResource(r)
		if err != nil {
			return err
		}
		files[product+"/product.yaml"] = true
		files[r+".yaml"] = true
	}
	for file := range files {
		u := fmt.Sprintf("%s/%s/mmv1/products/%s", rawGitHubBase, c.MagicModulesCommit, file)
		data, err := download(u)
		if err != nil {
			return err
		}
		target := filepath.Join(dir, mmv1Dir, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func download(u string) ([]byte, error) {
	resp, err := http.Get(u) //nolint:gosec // The URL is built from the checked-in config.
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", u, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading %s: %s", u, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// Generate converts the vendored definitions to schemas and Bicep types and
// writes them under dir/generated.
func Generate(dir string, c *Config) error {
	schemas, err := Schemas(dir, c)
	if err != nil {
		return err
	}

	if err := os.RemoveAll(filepath.Join(dir, schemasDir)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, schemasDir), 0o755); err != nil {
		return err
	}
	for _, s := range schemas {
		var data bytes.Buffer
		encoder := json.NewEncoder(&data)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(s); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, schemasDir, SchemaFileName(s.TypeName)), data.Bytes(), 0o644); err != nil {
			return err
		}
	}

	bicep, err := GenerateBicep(schemas, c.ExtensionVersion)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(dir, bicepDir)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, bicepDir), 0o755); err != nil {
		return err
	}
	for name, content := range map[string]string{"types.json": bicep.Types, "index.json": bicep.Index} {
		if err := os.WriteFile(filepath.Join(dir, bicepDir, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Schemas converts the vendored definitions that the config lists.
func Schemas(dir string, c *Config) ([]*Schema, error) {
	var schemas []*Schema
	for _, r := range c.Resources {
		s, err := schema(dir, c, r)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r, err)
		}
		schemas = append(schemas, s)
	}
	return schemas, nil
}

func schema(dir string, c *Config, r string) (*Schema, error) {
	productDir, _, err := splitResource(r)
	if err != nil {
		return nil, err
	}
	var product Product
	if err := readYAML(filepath.Join(dir, mmv1Dir, productDir, "product.yaml"), &product); err != nil {
		return nil, err
	}

	var raw map[string]any
	if err := readYAML(filepath.Join(dir, mmv1Dir, filepath.FromSlash(r)+".yaml"), &raw); err != nil {
		return nil, err
	}
	var override Override
	overridePath := filepath.Join(dir, overridesDir, filepath.FromSlash(r)+".yaml")
	if _, err := os.Stat(overridePath); err == nil {
		if err := readYAML(overridePath, &override); err != nil {
			return nil, err
		}
	}
	for key, value := range override.Resource {
		raw[key] = value
	}
	resource, err := decodeResource(raw)
	if err != nil {
		return nil, err
	}
	for _, path := range override.ExcludeProperties {
		p := findProperty(resource.Properties, strings.Split(path, "."))
		if p == nil {
			return nil, fmt.Errorf("override excludes unknown property %s", path)
		}
		p.Exclude = true
	}
	for path, o := range override.Properties {
		p := findProperty(resource.Properties, strings.Split(path, "."))
		if p == nil {
			return nil, fmt.Errorf("override sets unknown property %s", path)
		}
		o.apply(p)
	}

	service := c.Services[productDir]
	if service == "" {
		service = product.Name
	}
	typeName := fmt.Sprintf("GCP.%s/%s", service, resource.Name)
	return Convert(&product, resource, typeName, c.APIVersion)
}

func decodeResource(raw map[string]any) (*Resource, error) {
	data, err := yaml.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var r Resource
	if err := yaml.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// findProperty finds a property by the names along its path. Array items are
// stepped into implicitly.
func findProperty(properties []Property, path []string) *Property {
	for i := range properties {
		p := &properties[i]
		if p.Name != path[0] {
			continue
		}
		if len(path) == 1 {
			return p
		}
		if p.Type == "Array" && p.ItemType != nil {
			return findProperty(p.ItemType.Properties, path[1:])
		}
		return findProperty(p.Properties, path[1:])
	}
	return nil
}

func readYAML(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal(data, out); err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	return nil
}

func splitResource(r string) (string, string, error) {
	product, resource, ok := strings.Cut(r, "/")
	if !ok || product == "" || resource == "" || strings.Contains(resource, "/") {
		return "", "", fmt.Errorf("resource %q must be <product>/<Resource>", r)
	}
	return product, resource, nil
}

// SchemaFileName names a schema file after its type, in lowercase with `.` and
// `/` replaced by `-`, such as gcp-storage-bucket.json.
func SchemaFileName(typeName string) string {
	return strings.NewReplacer(".", "-", "/", "-").Replace(strings.ToLower(typeName)) + ".json"
}
