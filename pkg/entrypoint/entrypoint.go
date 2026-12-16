/*
A Golang replica of j2cli from Python. Designed for allowing easy templating
of files using Jinja2-like syntax (from the Pongo2 engine).

Extremely useful for building Docker files when you don't want to pull in all of
python.
*/

package entrypoint

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/wrouesnel/p2cli/pkg/fileconsts"
	"github.com/wrouesnel/p2cli/version"

	"github.com/alecthomas/kong"
	"github.com/flosch/pongo2/v8"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"github.com/wrouesnel/p2cli/pkg/errdefs"

	"github.com/kballard/go-shellquote"
	"github.com/wrouesnel/p2cli/pkg/templating"

	"gopkg.in/yaml.v2"

	"go.uber.org/zap"
)

// Copied from pongo2.context.
var reIdentifiers = regexp.MustCompile("^[a-zA-Z0-9_]+$")

// SupportedType is an enumeration of data types we support.
type SupportedType int

const (
	// TypeUnknown is the default error type.
	TypeUnknown SupportedType = iota
	// TypeJSON is JSON.
	TypeJSON SupportedType = iota
	// TypeYAML is YAML.
	TypeYAML SupportedType = iota
	// TypeEnv is key=value pseudo environment files.
	TypeEnv SupportedType = iota
)

// DataSource is an enumeration of the sources of input data we can take.
type DataSource int

const (
	// SourceEnv means input comes from environment variables.
	SourceEnv DataSource = iota
	// SourceEnvKey means input comes from the value of a specific environment key.
	SourceEnvKey DataSource = iota
	// SourceStdin means input comes from stdin.
	SourceStdin DataSource = iota
	// SourceFile means input comes from a file.
	SourceFile DataSource = iota
)

//nolint:gochecknoglobals
var dataFormats = map[string]SupportedType{
	"json": TypeJSON,
	"yaml": TypeYAML,
	"yml":  TypeYAML,
	"env":  TypeEnv,
}

const (
	FormatAuto = "auto"
)

type Options struct {
	Logging struct {
		Level  string `default:"warning" help:"logging level"`
		Format string `default:"console" enum:"console,json"  help:"logging format (${enum})"`
	} `embed:"" prefix:"logging."`

	DumpInputData bool `help:"Print Go serialization to stderr and then exit" name:"debug"`

	UseEnvKey    bool   `help:"Treat --input as the name of an environment variable holding the input data. Give its format with --format."`
	Format       string `default:"auto"                                                                                                     enum:"auto,env,json,yml,yaml" help:"Input data format" short:"f"`
	IncludeEnv   bool   `help:"Implicitly include environment variables in addition to any supplied data"`
	TemplateFile string `help:"Template file to process"                                                                                    name:"template"               required:""              short:"t"`
	DataFile     string `help:"Input data path. Leave blank for stdin."                                                                     name:"input"                  short:"i"`
	OutputFile   string `help:"Output file. Leave blank for stdout."                                                                        name:"output"                 short:"o"`

	TarFile string `default:"" help:"Output content as a tar file with the given name or to stdout (-)" name:"tar"`

	CustomFilters     string `help:"Enable custom P2 filters"                                              name:"enable-filters"`
	CustomFilterNoops bool   `help:"Enable all custom filters in no-op mode. Supercedes --enable-filters." name:"enable-noop-filters"`

	Autoescape bool `help:"Enable autoescaping"`

	DirectoryMode     bool   `help:"Treat template path as directory-tree, output path as target directory"`
	FilenameSubstrDel string `help:"Delete a given substring in the output filename (only applies to --directory-mode)" name:"directory-mode-filename-substr-del"`

	DirectoryInclude []string `help:"Only render files matching this glob (file name, or relative path if it contains '/'); copy other files unchanged. Repeatable. Only applies to --directory-mode." name:"directory-mode-include"`

	InputRootKey string `help:"If specified, the input will be placed under a common subkey rather then in the root context. Use this when the input may contain invalid root context names."`

	Version kong.VersionFlag `help:"Print the version and exit"`
}

// CustomFilterSpec is a map of custom filters p2 implements. These are gated
// behind the --enable-filter command line option as they can have unexpected
// or even unsafe behavior (i.e. templates gain the ability to make filesystem
// modifications). Disabled filters are stubbed out to allow for debugging.
type CustomFilterSpec struct {
	FilterFunc pongo2.FilterFunction
	NoopFunc   pongo2.FilterFunction
}

//nolint:gochecknoglobals
var customFilters = map[string]CustomFilterSpec{
	"write_file": {filterWriteFile, filterNoopPassthru},
	"make_dirs":  {filterMakeDirs, filterNoopPassthru},
}

// ErrUnsupportedDataSource is returned for a data source which is not read from raw input.
var ErrUnsupportedDataSource = stderrors.New("unsupported data source")

func readRawInput(env map[string]string, stdIn io.Reader, name string, source DataSource) ([]byte, error) {
	var data []byte
	var err error
	//nolint:exhaustive
	switch source {
	case SourceStdin:
		name = "-"
		data, err = io.ReadAll(stdIn)
	case SourceFile:
		data, err = os.ReadFile(name)
	case SourceEnvKey:
		data = []byte(env[name])
	default:
		return nil, fmt.Errorf("readRawInput: %w %d for %q", ErrUnsupportedDataSource, source, name)
	}

	if err != nil {
		zap.L().Error("Could not read data", zap.Error(err), zap.String("filename", name))
		return nil, errors.Wrap(err, "readRawInput")
	}
	return data, nil
}

// parseEnvFile parses key=value lines. Values may be shell-quoted, but must be a single word.
func parseEnvFile(rawInput []byte, inputData map[string]any) error {
	lineScanner := bufio.NewScanner(bytes.NewReader(rawInput))
	for lineScanner.Scan() {
		keyval := lineScanner.Text()
		const expectedFragments = 2
		splitKeyVal := strings.SplitN(keyval, "=", expectedFragments)
		if len(splitKeyVal) != expectedFragments {
			return errdefs.EnvironmentVariablesError{
				Reason:    "Could not find an equals value to split on",
				RawEnvVar: keyval,
			}
		}
		// File values should support sh-escaped strings, whereas the
		// raw environment will accept *anything* after the = sign.
		values, err := shellquote.Split(splitKeyVal[1])
		if err != nil {
			return errdefs.EnvironmentVariablesError{
				Reason:    err.Error(),
				RawEnvVar: keyval,
			}
		}

		// More than 1 value is invalid in sourced files, and we don't want
		// to try parsing shell arrays.
		if len(values) > 1 {
			return errdefs.EnvironmentVariablesError{
				Reason:    "Improperly escaped environment variable. p2 does not parse arrays.",
				RawEnvVar: keyval,
			}
		}

		// An empty value (KEY=) splits into no words.
		inputData[splitKeyVal[0]] = strings.Join(values, "")
	}
	return errors.Wrap(lineScanner.Err(), "parseEnvFile")
}

type LaunchArgs struct {
	StdIn  io.Reader
	StdOut io.Writer
	StdErr io.Writer
	Env    map[string]string
	Args   []string
}

// Entrypoint implements the actual functionality of the program so it can be called inline from testing.
// env is normally passed the environment variable array.
//
//nolint:funlen,gocognit,gocyclo,cyclop,maintidx
func Entrypoint(args LaunchArgs) int {
	var err error
	options := Options{}

	// Filter invalid environment variables.
	args.Env = lo.OmitBy(args.Env, func(key string, value string) bool {
		return !reIdentifiers.MatchString(key)
	})

	// Command line parsing can now happen
	parser := lo.Must(kong.New(&options, kong.Description(version.Description), kong.Vars{
		"version": version.Version,
	}))
	_, err = parser.Parse(args.Args)
	if err != nil {
		_, _ = fmt.Fprintf(args.StdErr, "Argument error: %s", err.Error())
		return 1
	}

	// Initialize logging as soon as possible
	logConfig := zap.NewProductionConfig()
	levelErr := logConfig.Level.UnmarshalText([]byte(options.Logging.Level))
	logConfig.Encoding = options.Logging.Format

	// Build only fails for an unknown encoding, which kong's enum already rejects.
	logger := lo.Must(logConfig.Build())

	// Install as the global logger
	zap.ReplaceGlobals(logger)

	if levelErr != nil {
		logger.Warn("Invalid logging level, using the default", zap.String("level", options.Logging.Level), zap.Error(levelErr))
	}

	cwd, err := os.Getwd()
	if err != nil {
		logger.Error("Error getting working directory", zap.Error(err))
		return 1
	}

	//nolint:nestif
	if options.DirectoryMode {
		tst, err := os.Stat(options.TemplateFile)
		if err != nil || !tst.IsDir() {
			logger.Error("Template path must be a directory in directory mode", zap.String("template_file", options.TemplateFile), zap.Error(err))
			return 1
		}

		ost, err := os.Stat(options.OutputFile)
		if err == nil {
			if !ost.IsDir() {
				logger.Error("Output path must be an existing directory in directory mode", zap.String("output_path", options.OutputFile))
				return 1
			}
		} else if options.TarFile == "" {
			// Allow non-existent output path if outputting to a tar file
			logger.Error("Error calling stat on output path", zap.Error(err))
			return 1
		}
	} else if options.TarFile != "" && (options.OutputFile == "" || options.OutputFile == "-") {
		logger.Error("--tar without --directory-mode needs --output, the name of the file in the tar file")
		return 1
	}

	// Filters are registered on each template set as it is created.
	filters := map[string]pongo2.FilterFunction{}

	// Register custom filter functions.
	if options.CustomFilterNoops {
		for filter, spec := range customFilters {
			filters[filter] = spec.NoopFunc
		}
	} else if options.CustomFilters != "" {
		for filter := range strings.SplitSeq(options.CustomFilters, ",") {
			spec, found := customFilters[filter]
			if !found {
				logger.Error("This version of p2 does not support the specified custom filter", zap.String("filter_name", filter))
				return 1
			}

			filters[filter] = spec.FilterFunc
		}
	}

	// filterSet is passed to executeTemplate so it can vary parameters within the filter space as it goes.
	filterSet := templating.NewFilterSet()

	// The file attribute filters act on filterSet, which is updated for each file executed.
	filters["SetOwner"] = filterSet.FilterSetOwner
	filters["SetGroup"] = filterSet.FilterSetGroup
	filters["SetMode"] = filterSet.FilterSetMode

	// Standard suite of custom helpers
	filters["indent"] = filterSet.FilterIndent
	filters["replace"] = filterSet.FilterReplace

	filters["to_json"] = filterSet.FilterToJSON
	filters["to_yaml"] = filterSet.FilterToYAML
	filters["to_toml"] = filterSet.FilterToTOML

	filters["to_base64"] = filterSet.FilterToBase64
	filters["from_base64"] = filterSet.FilterFromBase64

	filters["string"] = filterSet.FilterString
	filters["bytes"] = filterSet.FilterBytes

	filters["to_gzip"] = filterSet.FilterToGzip
	filters["from_gzip"] = filterSet.FilterFromGzip

	// Determine mode of operations. kong's enum guarantees options.Format is
	// "auto" or a key of dataFormats.
	var fileFormat SupportedType
	var inputSource DataSource

	switch {
	case options.DataFile == "" && options.Format == FormatAuto:
		fileFormat = TypeEnv
		inputSource = SourceEnv
	case options.DataFile == "":
		fileFormat = dataFormats[options.Format]
		inputSource = SourceStdin
	case options.Format == FormatAuto:
		var ok bool
		fileFormat, ok = dataFormats[strings.TrimLeft(path.Ext(options.DataFile), ".")]
		if !ok {
			logger.Error("Unrecognized file extension. If the file is in a supported format, try specifying it explicitly.")
			return 1
		}
		inputSource = SourceFile
	default:
		fileFormat = dataFormats[options.Format]
		inputSource = SourceFile
	}

	if options.UseEnvKey && options.DataFile == "" {
		logger.Error("--use-env-key is incompatible with stdin file input.")
		return 1
	} else if options.UseEnvKey {
		inputSource = SourceEnvKey
	}

	// Get the input context
	inputData := make(map[string]any)

	if inputSource == SourceEnv {
		if options.IncludeEnv {
			logger.Warn("--include-env has no effect when data source is already the environment")
		}
		for k, v := range args.Env {
			inputData[k] = v
		}
	} else {
		rawInput, err := readRawInput(args.Env, args.StdIn, options.DataFile, inputSource)
		if err != nil {
			return 1
		}
		//nolint:exhaustive
		switch fileFormat {
		case TypeEnv:
			err = parseEnvFile(rawInput, inputData)
		case TypeYAML:
			err = yaml.Unmarshal(rawInput, &inputData)
		default:
			err = json.Unmarshal(rawInput, &inputData)
		}
		if err != nil {
			logger.Error("Error parsing input data:", zap.Error(err), zap.String("template", options.TemplateFile), zap.String("data", options.DataFile))
			return 1
		}
	}

	if options.IncludeEnv {
		logger.Info("Including environment variables")
		for k, v := range args.Env {
			inputData[k] = v
		}
	}

	if options.InputRootKey != "" {
		oldInputData := inputData
		inputData = make(map[string]any)
		inputData[options.InputRootKey] = oldInputData
	}

	if options.DumpInputData {
		_, _ = fmt.Fprintln(args.StdErr, inputData)
	}

	setOptions := templating.SetOptions{Filters: filters, Autoescape: options.Autoescape}

	// Load all templates, keyed by their absolute output path. relPaths holds each
	// output's path relative to the output directory (empty outside directory mode).
	templates := make(map[string]*templating.LoadedTemplate)
	inputMaps := make(map[string]string)
	relPaths := make(map[string]string)

	absPath := func(p string) string {
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Join(cwd, p)
	}

	rootDir := cwd
	if options.DirectoryMode {
		rootDir = absPath(options.OutputFile)
	}

	//nolint:nestif
	if options.DirectoryMode {
		err := fs.WalkDir(os.DirFS(options.TemplateFile), ".", func(slashRelPath string, entry fs.DirEntry, err error) error {
			if err != nil {
				logger.Error("Error walking directory tree", zap.Error(err))
				return err
			}

			if entry.IsDir() {
				return nil
			}

			relPath := filepath.FromSlash(slashRelPath)
			templatePath := filepath.Join(options.TemplateFile, relPath)

			var tmpl *templating.LoadedTemplate
			included, err := isTemplateIncluded(relPath, options.DirectoryInclude)
			if err != nil {
				logger.Error("Invalid --directory-mode-include pattern", zap.Error(err))
				return err
			}
			if included {
				logger.Debug("Template file", zap.String("template_file", relPath))
				tmpl = templating.LoadTemplate(templatePath, setOptions)
			} else {
				logger.Debug("Copying file", zap.String("file", relPath))
				tmpl = templating.LoadRaw(templatePath)
			}
			if tmpl == nil {
				logger.Error("Error loading template", zap.String("path", templatePath))
				return errors.New("Error loading template")
			}

			newRelPath := transformFileName(relPath, options)
			outputPath := filepath.Join(rootDir, newRelPath)

			if tmpl.TemplateSet != nil {
				// Set the global p2 variables on the template set
				tmpl.TemplateSet.Globals.Update(pongo2.Context{"p2": map[string]string{
					"OutputPath":    outputPath,
					"OutputName":    filepath.Base(outputPath),
					"OutputDir":     filepath.Dir(outputPath),
					"OutputRelPath": newRelPath,
					"OutputRelDir":  filepath.Dir(newRelPath),
				}})
			}

			templates[outputPath] = tmpl
			inputMaps[outputPath] = templatePath
			relPaths[outputPath] = newRelPath
			return nil
		})
		if err != nil {
			logger.Error("Error while walking input directory path", zap.String("template_file", options.TemplateFile))
			return 1
		}
	} else {
		// Just load the template as the output file
		tmpl := templating.LoadTemplate(options.TemplateFile, setOptions)
		if tmpl == nil {
			logger.Error("Error loading template:", zap.String("template_file", options.TemplateFile))
			return 1
		}

		outputPath := ""
		if options.OutputFile != "" {
			outputPath = absPath(options.OutputFile)
		}

		tmpl.TemplateSet.Globals.Update(pongo2.Context{"p2": map[string]string{
			"OutputPath":    templating.StdOutVal,
			"OutputName":    templating.StdOutVal,
			"OutputDir":     rootDir,
			"OutputRelPath": templating.StdOutVal,
			"OutputRelDir":  ".",
		}})

		templates[outputPath] = tmpl
		inputMaps[outputPath] = templating.StdOutVal
	}

	// Configure output path
	var templateEngine *templating.TemplateEngine
	// closeOutput, if set, finishes the output after every template has been executed.
	var closeOutput func() error
	switch {
	case options.TarFile != "":
		fileOut := args.StdOut
		closeFile := func() error { return nil }
		if options.TarFile != "-" {
			tarFile, err := os.OpenFile(options.TarFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(fileconsts.OS_ALL_RWX))
			if err != nil {
				logger.Error("Error opening tar file for output", zap.Error(err))
				return 1
			}
			fileOut = tarFile
			closeFile = tarFile.Close
		}
		tarWriter := tar.NewWriter(fileOut)
		closeOutput = func() error {
			return stderrors.Join(
				errors.Wrap(tarWriter.Close(), "entrypoint: finishing tar file failed"),
				errors.Wrap(closeFile(), "entrypoint: closing tar file failed"))
		}
		templateEngine = &templating.TemplateEngine{
			PrepareOutput: func(inputData pongo2.Context, outputPath string) (io.Writer, func() error, error) {
				header := &tar.Header{
					Typeflag: tar.TypeReg,
					Name:     filepath.Join(options.OutputFile, relPaths[outputPath]),
					Mode:     fileconsts.OS_ALL_RWX,
				}

				// Modify filterSet so we receive the Chown/Chmod operations
				filterSet.Chown = func(name string, uid, gid int) error {
					if uid != -1 {
						header.Uid = uid
					}
					if gid != -1 {
						header.Gid = gid
					}
					return nil
				}
				filterSet.Chmod = func(name string, mode os.FileMode) error {
					header.Mode = int64(mode)
					return nil
				}

				// Setup a buffer for the output
				buf := new(bytes.Buffer)

				finalizer := func() error {
					header.Size = int64(buf.Len())
					if err := tarWriter.WriteHeader(header); err != nil {
						return errors.Wrap(err, "entrypoint: write header for tar file failed")
					}
					_, err := tarWriter.Write(buf.Bytes())
					return errors.Wrap(err, "entrypoint: write file body for tar file failed")
				}

				return buf, finalizer, nil
			},
		}

	case options.DirectoryMode:
		for outputPath := range templates {
			if err := os.MkdirAll(filepath.Dir(outputPath), os.FileMode(fileconsts.OS_ALL_RWX)); err != nil {
				logger.Error("Error while creating directory for output", zap.Error(err))
			}
		}
		templateEngine = &templating.TemplateEngine{
			PrepareOutput: func(inputData pongo2.Context, outputPath string) (io.Writer, func() error, error) {
				// write_file and make_dirs act relative to the output file's directory.
				if err := os.Chdir(filepath.Dir(outputPath)); err != nil {
					return nil, nil, fmt.Errorf("could not change to template output path directory: %w", err)
				}

				fileOut, err := os.OpenFile(outputPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(fileconsts.OS_ALL_RWX))
				if err != nil {
					return nil, nil, stderrors.Join(
						errors.Wrap(err, "entrypoint: error opening output file for writing"),
						errors.Wrap(os.Chdir(cwd), "entrypoint: could not change back to original working directory"))
				}

				finalizer := func() error {
					return stderrors.Join(
						errors.Wrap(os.Chdir(cwd), "entrypoint: could not change back to original working directory"),
						errors.Wrap(fileOut.Close(), "entrypoint: error closing file after writing"))
				}

				return fileOut, finalizer, nil
			},
		}

	case options.OutputFile != "-" && options.OutputFile != "":
		templateEngine = &templating.TemplateEngine{
			PrepareOutput: func(inputData pongo2.Context, outputPath string) (io.Writer, func() error, error) {
				fileOut, err := os.OpenFile(outputPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(fileconsts.OS_ALL_RWX))
				if err != nil {
					return nil, nil, errors.Wrap(err, "entrypoint: error opening output file for writing")
				}

				finalizer := func() error {
					return errors.Wrap(fileOut.Close(), "entrypoint: error closing file after writing")
				}

				return fileOut, finalizer, nil
			},
		}

	default:
		templateEngine = &templating.TemplateEngine{
			PrepareOutput: func(inputData pongo2.Context, outputPath string) (io.Writer, func() error, error) {
				return args.StdOut, nil, nil
			},
		}
	}

	failed := false
	for outputPath, tmpl := range templates {
		if err := templateEngine.ExecuteTemplate(filterSet, tmpl, inputData, outputPath); err != nil {
			logger.Error("Failed to execute template", zap.Error(err), zap.String("template_path", inputMaps[outputPath]), zap.String("output_path", outputPath))
			failed = true
		}
	}

	if closeOutput != nil {
		if err := closeOutput(); err != nil {
			logger.Error("Failed to finish output", zap.Error(err))
			failed = true
		}
	}

	if failed {
		logger.Error("Errors encountered during template processing")
		return 1
	}

	return 0
}

// isTemplateIncluded reports whether the file at relPath (relative to the template
// directory) should be rendered as a template. With no patterns every file is a template.
// A pattern containing a '/' is matched against the slash-separated relative path,
// otherwise against the file name.
func isTemplateIncluded(relPath string, patterns []string) (bool, error) {
	if len(patterns) == 0 {
		return true, nil
	}
	slashPath := filepath.ToSlash(relPath)
	for _, pattern := range patterns {
		target := path.Base(slashPath)
		if strings.Contains(pattern, "/") {
			target = slashPath
		}
		matched, err := path.Match(pattern, target)
		if err != nil {
			return false, fmt.Errorf("pattern %q: %w", pattern, err)
		}
		if matched {
			return true, nil
		}
	}
	return false, nil
}

// transformFileName applies modifications specified by the user to the resulting output filename
// This function is only invoked in Directory Mode.
func transformFileName(relPath string, options Options) string {
	filename := filepath.Base(relPath)
	transformedFileName := strings.ReplaceAll(filename, options.FilenameSubstrDel, "")
	return filepath.Join(filepath.Dir(relPath), transformedFileName)
}
