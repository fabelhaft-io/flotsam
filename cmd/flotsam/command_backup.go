package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/fabelhaft-io/flotsam/internal/config"
	"github.com/fabelhaft-io/flotsam/internal/engine"
	"github.com/fabelhaft-io/flotsam/internal/redaction"
	"github.com/fabelhaft-io/flotsam/pkg/setting"
	"github.com/fabelhaft-io/flotsam/pkg/storage"
)

const backupSummary = `Usage:
  flotsam backup <url|provider>... [-o <directory>]
  flotsam backup -c <config.json> [-s <source>]

Back up the given URLs, or everything a provider's token can access, without a
config file. Or back up the sources of a config file.

`

// defaultOutputDirectory is where quick backups go without -o: a relative
// directory, so trying flotsam never writes somewhere unexpected.
const defaultOutputDirectory = "backups"

// backup runs `flotsam backup`. There are two modes, a config file or a quick
// backup of URLs and provider names, and both build a config.Config and run it
// with the same engine, so they behave identically from there on.
func (command *cli) backup(ctx context.Context, arguments []string) int {
	flags := command.newFlagSet("backup", backupSummary)
	var configPath, sourceName, outputDirectory string
	flags.StringVar(&configPath, "config", "", "back up the sources in this config `file`")
	flags.StringVar(&configPath, "c", "", "shorthand for -config")
	flags.StringVar(&sourceName, "source", "", "with -config, back up only this `source`")
	flags.StringVar(&sourceName, "s", "", "shorthand for -source")
	flags.StringVar(&outputDirectory, "output", "", "for quick backups, write to this `directory` (default \"backups\")")
	flags.StringVar(&outputDirectory, "o", "", "shorthand for -output")
	positional, code, proceed := parse(flags, arguments)
	if !proceed {
		return code
	}

	// Combinations that mix the two modes are rejected instead of letting one
	// win, because either guess could back up something other than intended.
	var file *config.File
	var err error
	switch {
	case configPath != "" && len(positional) > 0:
		return command.usageError(flags, "use either -config or URLs and provider names, not both")
	case configPath != "" && outputDirectory != "":
		return command.usageError(flags, "-output is for quick backups; set the storage path in the config file instead")
	case configPath == "" && sourceName != "":
		return command.usageError(flags, "-source needs -config")
	case configPath != "":
		file, err = config.Load(configPath)
	case len(positional) > 0:
		if outputDirectory == "" {
			outputDirectory = defaultOutputDirectory
		}
		file, err = config.FromArguments(positional, outputDirectory)
	default:
		return command.usageError(flags, "name the URLs or providers to back up, or a config file with -config")
	}
	if err != nil {
		return command.fail(err)
	}
	configuration, err := file.Resolve(config.Options{LookupEnvironment: command.lookupEnvironment, Only: sourceName})
	if err != nil {
		return command.fail(err)
	}

	return command.runBackup(ctx, configuration, configPath)
}

// runBackup backs up the sources of a checked configuration and logs the run.
// configPath is only logged; it is empty for quick backups.
func (command *cli) runBackup(ctx context.Context, configuration *config.Config, configPath string) int {
	started := time.Now()
	logFile, logError := createLogFile(configuration.Logs, started)
	logPath := "none"
	if logError == nil {
		defer func() { _ = logFile.Close() }()
		logPath = logFile.Name()
		// From here on, everything printed to stderr also goes to the file,
		// including errors that aren't log records. Stderr comes first, so a
		// full disk can't silence the terminal.
		command.stderr = io.MultiWriter(command.stderr, logFile)
	}

	// The engine redacts what each source logs, but this function's own
	// lines and storage errors don't pass through it. Log files are kept and
	// attached to bug reports, so nothing may reach them unredacted.
	secrets := setting.SecretValues(configuration.Storage.Info.Settings, configuration.Storage.Input)
	var names []string
	for _, source := range configuration.Sources {
		names = append(names, source.Name)
		secrets = append(secrets, setting.SecretValues(source.Provider.Settings, source.Input)...)
	}
	redactor := redaction.New(secrets...)
	logger := slog.New(redactor.Handler(slog.NewTextHandler(command.stderr, nil)))
	if logError != nil {
		// A missing log is a smaller problem than a missing backup.
		logger.Warn("can't create a log file, continuing without one", "error", logError)
	}
	logger.Info("run started", "version", resolveVersion(), "config", configPath,
		"sources", strings.Join(names, ","), "storage", configuration.Storage.Info.Name, "log", logPath)

	store, err := configuration.Storage.Info.New(configuration.Storage.Input)
	if err != nil {
		return command.fail(redactor.Error(err))
	}
	runner := &engine.Engine{
		Storage: store,
		Logger:  logger,
		Version: resolveVersion(),
		Now:     time.Now,
	}
	results, err := runner.Run(ctx, configuration.Sources)
	if err != nil {
		return command.fail(err)
	}
	count := make(map[engine.Status]int)
	for _, result := range results {
		count[result.Status]++
	}
	logger.Info("run finished",
		"complete", count[engine.StatusComplete],
		"partial", count[engine.StatusPartial],
		"failed", count[engine.StatusFailed],
		"duration", time.Since(started).Round(time.Millisecond),
		"log", logPath,
	)
	return command.printResults(store, results)
}

// createLogFile creates the log file of a run that started at started.
//
// It is a plain local file rather than part of a snapshot or the storage: a
// run can have several snapshots, their manifests are written before the run
// ends, and storage only keeps files that were closed properly, so the log of
// a crashed run would be lost.
func createLogFile(directory string, started time.Time) (*os.File, error) {
	// Logs name private repositories, so only the owner may read them, as
	// with backups. CreateTemp already creates files that way.
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	// The random part keeps two runs started in the same second apart, such
	// as two cron jobs for different sources.
	return os.CreateTemp(filepath.Clean(directory), started.UTC().Format(engine.TimestampLayout)+"-*.log")
}

// printResults prints one line per source and returns exitFailure unless
// every backup is complete. The summary goes to stdout and the logs to
// stderr, so a script can capture the summary without the log noise.
func (command *cli) printResults(store storage.Storage, results []engine.Result) int {
	code := exitSuccess
	table := tabwriter.NewWriter(command.stdout, 0, 0, 2, ' ', 0)
	for _, result := range results {
		location := result.Snapshot
		if locator, isLocator := store.(storage.Locator); isLocator {
			location = locator.Location(result.Snapshot)
		}
		var detail string
		switch result.Status {
		case engine.StatusComplete:
			detail = fmt.Sprintf("%d files in %s", result.Files, location)
		case engine.StatusPartial:
			detail = fmt.Sprintf("%d files in %s, %d warnings (see manifest.json)", result.Files, location, len(result.Warnings))
			code = exitFailure
		default:
			detail = result.Failure.Error()
			code = exitFailure
		}
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\n", result.Source, result.Status, detail)
	}
	_ = table.Flush()
	return code
}
