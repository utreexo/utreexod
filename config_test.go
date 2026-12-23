package main

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCreateDefaultConfigFile(t *testing.T) {
	// find out where the sample config lives
	_, path, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatalf("Failed finding config file path")
	}
	sampleConfigFile := filepath.Join(filepath.Dir(path), "sample-utreexod.conf")

	// Setup a temporary directory
	tmpDir, err := ioutil.TempDir("", "utreexod")
	if err != nil {
		t.Fatalf("Failed creating a temporary directory: %v", err)
	}
	testpath := filepath.Join(tmpDir, "test.conf")

	// copy config file to location of btcd binary
	data, err := ioutil.ReadFile(sampleConfigFile)
	if err != nil {
		t.Fatalf("Failed reading sample config file: %v", err)
	}
	appPath, err := filepath.Abs(filepath.Dir(os.Args[0]))
	if err != nil {
		t.Fatalf("Failed obtaining app path: %v", err)
	}
	tmpConfigFile := filepath.Join(appPath, "sample-utreexod.conf")
	err = ioutil.WriteFile(tmpConfigFile, data, 0644)
	if err != nil {
		t.Fatalf("Failed copying sample config file: %v", err)
	}

	// Clean-up
	defer func() {
		os.Remove(testpath)
		os.Remove(tmpConfigFile)
		os.Remove(tmpDir)
	}()

	err = createDefaultConfigFile(testpath)
	if err != nil {
		t.Fatalf("Failed to create a default config file: %v", err)
	}
}

func TestLoadConfigInvalidExtendedPubKeyWithAddrType(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{
			name:  "missing colon",
			value: "xpub12345",
		},
		{
			name:  "too many colons",
			value: "xpub12345:p2wpkh:extra",
		},
		{
			name:  "unsupported address type",
			value: "xpub12345:p2tr",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			cfgFile := filepath.Join(tmpDir, "utreexod.conf")
			if err := os.WriteFile(cfgFile, nil, 0600); err != nil {
				t.Fatalf("write temp config: %v", err)
			}

			origArgs := os.Args
			origHome := defaultHomeDir
			origParams := activeNetParams
			origRotator := logRotator
			t.Cleanup(func() {
				// loadConfig opens a log rotator in tmpDir, so close it
				// before the temp dir is removed.
				if logRotator != nil && logRotator != origRotator {
					logRotator.Close()
				}
				logRotator = origRotator
				os.Args = origArgs
				defaultHomeDir = origHome
				activeNetParams = origParams
			})

			defaultHomeDir = tmpDir
			os.Args = []string{
				"utreexod",
				"--configfile=" + cfgFile,
				"--datadir=" + filepath.Join(tmpDir, "data"),
				"--logdir=" + filepath.Join(tmpDir, "logs"),
				"--watchonlywallet",
				"--registerextendedpubkeyswithaddresstypetowatchonlywallet=" + tc.value,
			}

			_, _, err := loadConfig()
			if err == nil {
				t.Fatalf("expected loadConfig error for %q, got nil", tc.value)
			}
		})
	}
}
