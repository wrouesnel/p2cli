package templating

import (
	stderrors "errors"
	"io"

	"github.com/flosch/pongo2/v8"
	"github.com/pkg/errors"
)

type TemplateEngine struct {
	// PrepareOutput is invoked before the engine writes a file and must return a writer
	// which directs the byte output to correct location, and a finalizer function which
	// can be called to finish the write operation.
	PrepareOutput func(inputData pongo2.Context, outputPath string) (io.Writer, func() error, error)
}

// ExecuteTemplate renders tmpl (or copies it, if it is a raw file) to the writer
// PrepareOutput returns for outputPath. The finalizer runs even if rendering fails,
// so the output is always closed.
func (te *TemplateEngine) ExecuteTemplate(filterSet *FilterSet, tmpl *LoadedTemplate,
	inputData pongo2.Context, outputPath string) error {
	outputWriter, finalizer, err := te.PrepareOutput(inputData, outputPath)
	if err != nil {
		return errors.Wrap(err, "ExecuteTemplate")
	}

	if tmpl.Template == nil {
		_, err = outputWriter.Write(tmpl.Raw)
		err = errors.Wrap(err, "ExecuteTemplate copy error")
	} else {
		ctx := make(pongo2.Context)
		ctx.Update(inputData)

		// Parallelism risk! The file attribute filters act on whichever file
		// filterSet names, so templates must not be executed concurrently.
		filterSet.OutputFileName = outputPath
		err = errors.Wrap(tmpl.Template.ExecuteWriter(ctx, outputWriter), "ExecuteTemplate template error")
	}

	if finalizer != nil {
		err = stderrors.Join(err, errors.Wrap(finalizer(), "ExecuteTemplate finalizer error"))
	}
	return err
}
