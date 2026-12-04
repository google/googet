// Package settings stores various googet settings.
package settings

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/googet/v2/client"
	"github.com/google/googet/v2/goolib"
	"github.com/google/googet/v2/oswrap"
	"github.com/google/googet/v2/system"
	"github.com/google/logger"
	"gopkg.in/yaml.v3"
)

var (
	// RootDir is the googet root directory; set by SetRoot or Initialize.
	RootDir string
	// Confirm tracks whether we should prompt user; set by SetRoot or Initialize.
	Confirm bool
	// CacheLife is how long cached indexes are considered valid.
	// The default value can be overridden by googet.conf.
	CacheLife = 3 * time.Minute
	// LockFileMaxAge is the maximum age of a lock file before it's considered stale.
	LockFileMaxAge = 24 * time.Hour
	// Archs is the list of valid arches for the system.
	// Taken from googet.conf, or else derived from runtime.GOARCH.
	Archs []string
	// ProxyServer is used by the HTTP client; set from googet.conf.
	ProxyServer string
	// AllowUnsafeURL allows HTTP repos; set from googet.conf.
	AllowUnsafeURL bool
	// StrictConflicts enables strict enforcement of file ownership conflicts.
	StrictConflicts bool
	// Progress enables the download progress bar and install spinner on
	// interactive terminals; set from googet.conf (default true) and
	// overridden by an explicit -progress flag.
	Progress = true
)

// Initialize sets the root directory and reads googet.conf. It is SetRoot
// followed by LoadConf.
func Initialize(rootDir string, confirm bool) error {
	SetRoot(rootDir, confirm)
	return LoadConf()
}

// SetRoot sets the root directory, which the paths below depend on, and
// whether to prompt the user. It doesn't read any file.
func SetRoot(rootDir string, confirm bool) {
	RootDir = rootDir
	Confirm = confirm
}

// LoadConf reads the settings in googet.conf under the root directory. A
// missing googet.conf leaves the defaults in place; it returns an error if
// googet.conf exists but can't be read.
func LoadConf() error {
	return readConf(ConfFile())
}

// LockFile returns the path to the googet lock file.
func LockFile() string {
	return filepath.Join(RootDir, "googet.lock")
}

// StateFile returns the path to the JSON package state.
// DEPRECATED: The state file was replaced by the googet database.
func StateFile() string {
	return filepath.Join(RootDir, "googet.state")
}

// DBFile returns the path to the installed package state database.
func DBFile() string {
	return filepath.Join(RootDir, "googet.db")
}

// ConfFile returns the path to the googet configuration file.
func ConfFile() string {
	return filepath.Join(RootDir, "googet.conf")
}

// LogFile returns the path to the googet log.
func LogFile() string {
	return filepath.Join(RootDir, "googet.log")
}

// CacheDir returns the path to the index / package cache.
func CacheDir() string {
	return filepath.Join(RootDir, "cache")
}

// RepoDir returns the path to the repo config files.
func RepoDir() string {
	return filepath.Join(RootDir, "repos")
}

// conf represents a googet configuration file.
type conf struct {
	Archs           []string
	CacheLife       string
	LockFileMaxAge  string
	StallTimeout    string
	ProxyServer     string
	AllowUnsafeURL  bool
	StrictConflicts bool
	// Progress is a pointer so an absent key keeps the default of true.
	Progress *bool
	// InstallTimeout sets goolib.Timeout.
	InstallTimeout string
	// InactivityTimeout and InactivityMode set the goolib variables of the
	// same names.
	InactivityTimeout string
	InactivityMode    string
}

// readConf initializes settings based on the configuration file at filename.
// It returns an error if the file exists but can't be read.
func readConf(filename string) error {
	gc := &conf{}
	b, err := oswrap.ReadFileShared(filename)
	switch {
	case os.IsNotExist(err):
		// A missing file keeps the defaults.
	case err != nil:
		return fmt.Errorf("unable to read conf file: %w", err)
	default:
		// A parse error keeps the fields that decoded.
		if err := yaml.Unmarshal(b, gc); err != nil {
			logger.Errorf("Error unmarshalling conf file: %v", err)
		}
	}

	if gc.Archs != nil {
		Archs = gc.Archs
	} else {
		Archs, err = system.InstallableArchs()
		if err != nil {
			return fmt.Errorf("unable to determine installable architectures: %w", err)
		}
	}

	if gc.CacheLife != "" {
		cl, err := time.ParseDuration(gc.CacheLife)
		if err != nil {
			logger.Error(err)
		} else {
			CacheLife = cl
		}
	}

	if gc.LockFileMaxAge != "" {
		lfma, err := time.ParseDuration(gc.LockFileMaxAge)
		if err != nil {
			logger.Error(err)
		} else {
			LockFileMaxAge = lfma
		}
	}

	// A stall timeout of zero or less means the default.
	client.StallTimeout = client.DefaultStallTimeout
	if gc.StallTimeout != "" {
		st, err := time.ParseDuration(gc.StallTimeout)
		if err != nil {
			logger.Errorf("Invalid stalltimeout %q: %v", gc.StallTimeout, err)
		} else if st > 0 {
			client.StallTimeout = st
		} else {
			logger.Warningf("Ignoring non-positive stalltimeout %q; using default %v", gc.StallTimeout, client.DefaultStallTimeout)
		}
	}

	if gc.ProxyServer != "" {
		ProxyServer = gc.ProxyServer
	}

	goolib.Timeout = goolib.DefaultTimeout
	if gc.InstallTimeout != "" {
		it, err := time.ParseDuration(gc.InstallTimeout)
		if err != nil {
			logger.Errorf("Invalid installtimeout %q: %v", gc.InstallTimeout, err)
		} else {
			goolib.Timeout = it
		}
	}

	if gc.InactivityTimeout != "" {
		it, err := time.ParseDuration(gc.InactivityTimeout)
		if err != nil {
			logger.Errorf("Invalid inactivitytimeout %q: %v", gc.InactivityTimeout, err)
		} else {
			goolib.InactivityTimeout = it
		}
	}

	switch m := strings.ToLower(gc.InactivityMode); m {
	case "":
	case goolib.InactivityEnforce, goolib.InactivityMonitor, goolib.InactivityOff:
		goolib.InactivityMode = m
	default:
		logger.Errorf("Invalid inactivitymode %q, want %s, %s or %s", gc.InactivityMode, goolib.InactivityEnforce, goolib.InactivityMonitor, goolib.InactivityOff)
		// An invalid value falls back to monitor rather than leaving enforce in
		// effect, matching newWatch.
		goolib.InactivityMode = goolib.InactivityMonitor
	}

	AllowUnsafeURL = gc.AllowUnsafeURL
	StrictConflicts = gc.StrictConflicts
	Progress = true
	if gc.Progress != nil {
		Progress = *gc.Progress
	}
	return nil
}
