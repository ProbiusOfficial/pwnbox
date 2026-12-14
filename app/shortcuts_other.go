//go:build !windows

package main

func beginInstallIntegration(installDir, dataDir string) (*installIntegrationTransaction, error) {
	return &installIntegrationTransaction{
		applyFn: func() error {
			return registerInstall(installDir, dataDir)
		},
	}, nil
}
