package templating

import (
	"os"

	"github.com/flosch/pongo2/v6"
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

func LoadTemplate(templatePath string) *LoadedTemplate {
	logger := zap.L()
	// Load template
	templateBytes, err := os.ReadFile(templatePath)
	if err != nil {
		logger.Error("Could not read template file", zap.Error(err))
		return nil
	}

	templateString := string(templateBytes)

	templateSet := pongo2.NewSet(templatePath, pongo2.DefaultLoader)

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
