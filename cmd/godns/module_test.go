package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/geekychris/godns/internal/config"
	"github.com/geekychris/godns/internal/server"
)

// TestImportPath guards the module path so `go install
// github.com/geekychris/godns/cmd/godns@latest` keeps working.
func TestImportPath(t *testing.T) {
	root := filepath.Join("..", "..")
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(mod), "module github.com/geekychris/godns\n"))

	placeholder := "your" + "username" // spelled in two parts so this file doesn't match itself
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil || len(data) > 1<<20 {
			return nil
		}
		assert.NotContains(t, string(data), placeholder, path)
		return nil
	})
	require.NoError(t, err)
}

func TestInitCloudStack(t *testing.T) {
	logger = logrus.New()
	logger.SetLevel(logrus.FatalLevel)

	srv := server.NewDNSServer(config.CreateDefaultConfig(), logger)
	p, err := initCloudStack(srv, config.CreateDefaultConfig())
	require.NoError(t, err)
	assert.Nil(t, p, "disabled by default")

	cfg := config.CreateDefaultConfig()
	cfg.Plugins.CloudStack.Enabled = true
	cfg.Plugins.CloudStack.URL = "http://127.0.0.1:1"
	cfg.Plugins.CloudStack.Zone = "lab.example.com"
	p, err = initCloudStack(srv, cfg)
	require.NoError(t, err)
	require.NotNil(t, p)
	p.Stop()
	assert.True(t, p.Handles("web.svc.lab.example.com"))
}
