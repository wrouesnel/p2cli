package templating

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/flosch/pongo2/v8"
	"go.uber.org/zap"
)

type LoadedTemplate struct {
	Template    *pongo2.Template
	TemplateSet *pongo2.TemplateSet
	// Raw is set instead of Template for files which are copied verbatim
	// rather than rendered (see --directory-mode-include).
	Raw []byte
}

// LoadRaw loads a file which is to be copied to the output without templating.
func LoadRaw(path string) *LoadedTemplate {
	data, err := os.ReadFile(path)
	if err != nil {
		zap.L().Error("Could not read file", zap.Error(err), zap.String("path", path))
		return nil
	}
	return &LoadedTemplate{Raw: data}
}

// SetOptions configures each template set p2 creates.
type SetOptions struct {
	// Filters are p2's own filters. A filter with the name of a pongo2 builtin replaces it.
	Filters    map[string]pongo2.FilterFunction
	Autoescape bool
}

// NewSet creates a template set with p2's filters and autoescape setting for the
// template at templatePath. Relative names in {% import %}, {% include %} and
// {% extends %} are looked up in the working directory first, as before, and then
// next to the template.
func (o SetOptions) NewSet(templatePath string) (*pongo2.TemplateSet, error) {
	templateDir, err := filepath.Abs(filepath.Dir(templatePath))
	if err != nil {
		return nil, fmt.Errorf("resolving template directory: %w", err)
	}
	templateDirLoader, err := pongo2.NewLocalFileSystemLoader(templateDir)
	if err != nil {
		return nil, fmt.Errorf("creating template directory loader: %w", err)
	}
	set := pongo2.NewSet(templatePath, pongo2.DefaultLoader, templateDirLoader)
	set.SetAutoescape(o.Autoescape)
	for filterName, fn := range o.Filters {
		register := set.RegisterFilter
		if set.FilterExists(filterName) {
			register = set.ReplaceFilter
		}
		if err := register(filterName, fn); err != nil {
			return nil, fmt.Errorf("registering filter %s: %w", filterName, err)
		}
	}
	return set, nil
}

func LoadTemplate(templatePath string, options SetOptions) *LoadedTemplate {
	logger := zap.L()
	// Load template
	templateBytes, err := os.ReadFile(templatePath)
	if err != nil {
		logger.Error("Could not read template file", zap.Error(err))
		return nil
	}

	templateString := string(templateBytes)

	templateSet, err := options.NewSet(templatePath)
	if err != nil {
		logger.Error("Could not create template set", zap.Error(err))
		return nil
	}

	// Load the template to parse it and get it into the cache.
	tmpl, err := templateSet.FromString(templateString)
	if err != nil {
		logger.Error("Could not template file", zap.Error(err), zap.String("template", templatePath))
		return nil
	}

	return &LoadedTemplate{
		Template:    tmpl,
		TemplateSet: templateSet,
	}
}
