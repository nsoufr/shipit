// Package distribution holds the behavioral tests for the release installer
// (scripts/install.sh) and the GitHub release publish step
// (scripts/publish.sh). The tests run the scripts against a fake gh, a
// local fake GitHub REST API and stub Shipit executables in isolated
// temporary directories.
package distribution
