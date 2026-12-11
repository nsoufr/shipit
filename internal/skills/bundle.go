// Package skills installs Shipit's embedded skill bundle in personal harness roots.
package skills

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	bundleDir     = "bundle"
	skillFile     = "SKILL.md"
	manifestFile  = "manifest.json"
	maxSkillBytes = 64 << 10
	receiptPrefix = "<!-- shipit-skill/v1 "
	receiptSuffix = " -->\n"
)

//go:embed bundle
var embedded embed.FS

//go:embed bundle/shipit-investigate/SKILL.md
var investigationGuide string

//go:embed bundle/shipit-delegate/SKILL.md
var buildGuide string

//go:embed bundle/shipit-qa/SKILL.md
var qaGuide string

//go:embed bundle/shipit-tad/SKILL.md
var tadGuide string

// TADGuide supplies the bundled monitoring procedure to the native runner.
func TADGuide() string { return tadGuide }

// QAGuide returns the same procedure installed into the native harnesses.
func QAGuide() string { return qaGuide }

// BuildGuide returns the same guidance installed into the native harnesses.
func BuildGuide() string { return buildGuide }

var (
	ErrBundle = errors.New("invalid Shipit skill bundle")
	skillName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

// SkillDigest identifies the authored bytes of one skill before its receipt.
type SkillDigest struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// BundleVersion is an immutable version and its known skill identities.
type BundleVersion struct {
	Version int           `json:"version"`
	Skills  []SkillDigest `json:"skills"`
}

// BundleManifest lists the current files and recognized earlier identities.
// Retain historical identities when a released bundle can still be installed.
type BundleManifest struct {
	BundleVersion
	Previous []BundleVersion `json:"previous,omitempty"`
}

type bundle struct {
	manifest BundleManifest
	files    map[string][]byte
	versions map[int]map[string]string
	project  bool
}

// Manifest inspects the embedded bundle without probing or writing to a harness.
func Manifest() (BundleManifest, error) {
	b, err := loadBundle(embedded)
	return b.manifest, err
}

// Instructions returns a bundled skill's description and Markdown body
// without its frontmatter, for a harness that does not have it installed.
func Instructions(name string) (description, body string, err error) {
	return instructions(embedded, name)
}

func instructions(source fs.FS, name string) (string, string, error) {
	b, err := loadBundle(source)
	data, ok := b.files[name]
	if !ok {
		return "", "", errors.Join(err, fmt.Errorf("%w: no bundled skill %q", ErrBundle, name))
	}
	metadata, body, _ := skillFrontmatter(data)
	return strings.TrimSpace(metadata.Description), string(bytes.TrimSpace(body)), nil
}

// InvestigationGuide returns the same bundled guidance installed by init.
func InvestigationGuide() string {
	task, _, _ := strings.Cut(investigationGuide, "\n## Investigate a deployment probe\n\n")
	return task
}

// DeploymentProbeGuide selects project setup guidance independently of task shaping.
func DeploymentProbeGuide() string {
	_, probe, _ := strings.Cut(investigationGuide, "\n## Investigate a deployment probe\n\n")
	return probe
}

func loadBundle(source fs.FS) (bundle, error) {
	manifestBytes, err := fs.ReadFile(source, bundleDir+"/"+manifestFile)
	if err != nil {
		return bundle{}, fmt.Errorf("%w: read manifest: %w", ErrBundle, err)
	}
	b := bundle{files: make(map[string][]byte), versions: make(map[int]map[string]string)}
	if err := json.Unmarshal(manifestBytes, &b.manifest, json.RejectUnknownMembers(true)); err != nil {
		return bundle{}, fmt.Errorf("%w: decode manifest: %w", ErrBundle, err)
	}
	for _, version := range append(slices.Clone(b.manifest.Previous), b.manifest.BundleVersion) {
		if err := b.addVersion(version); err != nil {
			return bundle{}, err
		}
	}
	dirs, err := fs.ReadDir(source, bundleDir)
	if err != nil || len(dirs) != len(b.manifest.Skills)+1 {
		return bundle{}, fmt.Errorf("%w: manifest does not enumerate the bundle", ErrBundle)
	}
	for _, skill := range b.manifest.Skills {
		base := bundleDir + "/" + skill.Name
		entries, err := fs.ReadDir(source, base)
		if err != nil || len(entries) != 1 || entries[0].Name() != skillFile || !entries[0].Type().IsRegular() {
			return bundle{}, fmt.Errorf("%w: expected one %s for %s", ErrBundle, skillFile, skill.Name)
		}
		data, err := fs.ReadFile(source, base+"/"+skillFile)
		if err != nil || !validSkill(skill.Name, data) || digest(data) != skill.SHA256 {
			return bundle{}, fmt.Errorf("%w: invalid content or SHA-256 for %s", ErrBundle, skill.Name)
		}
		b.files[skill.Name] = data
	}
	return b, nil
}

func (b bundle) addVersion(version BundleVersion) error {
	if version.Version < 1 || version.Version > b.manifest.Version || len(version.Skills) == 0 ||
		b.versions[version.Version] != nil {
		return fmt.Errorf("%w: invalid or repeated version %d", ErrBundle, version.Version)
	}
	identities := make(map[string]string, len(version.Skills))
	for _, skill := range version.Skills {
		hash, err := hex.DecodeString(skill.SHA256)
		if len(skill.Name) > 64 || !skillName.MatchString(skill.Name) || identities[skill.Name] != "" ||
			err != nil || len(hash) != sha256.Size || skill.SHA256 != strings.ToLower(skill.SHA256) {
			return fmt.Errorf("%w: invalid skill identity in version %d", ErrBundle, version.Version)
		}
		identities[skill.Name] = skill.SHA256
	}
	b.versions[version.Version] = identities
	return nil
}

type skillMetadata struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

func skillFrontmatter(data []byte) (skillMetadata, []byte, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	rest, ok := bytes.CutPrefix(data, []byte("---\n"))
	header, body, closed := bytes.Cut(rest, []byte("\n---\n"))
	var metadata skillMetadata
	if !ok || !closed {
		return metadata, nil, ErrBundle
	}
	err := yaml.Unmarshal(header, &metadata)
	return metadata, body, err
}

func validSkill(name string, data []byte) bool {
	metadata, body, err := skillFrontmatter(data)
	return err == nil && metadata.Name == name && strings.TrimSpace(metadata.Description) != "" &&
		utf8.Valid(data) && len(bytes.TrimSpace(body)) != 0 && len(data) <= maxSkillBytes &&
		bytes.HasSuffix(data, []byte("\n")) && !bytes.Contains(data, []byte(receiptPrefix))
}

func digest(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func (b bundle) installedData(skill SkillDigest) []byte {
	if b.project {
		return fmt.Appendf(slices.Clone(b.files[skill.Name]), "%s%s%s", projectReceipt, skill.SHA256, receiptSuffix)
	}
	return fmt.Appendf(slices.Clone(b.files[skill.Name]), "%s%d %s%s",
		receiptPrefix, b.manifest.Version, skill.SHA256, receiptSuffix)
}

// Only a receipt matching known bytes of this skill confers ownership.
func (b bundle) installedVersion(name string, data []byte) int {
	if b.project {
		content, valid := projectSkillContent(name, data)
		switch {
		case !valid:
			return 0
		case bytes.Equal(content, b.files[name]):
			return b.manifest.Version
		default:
			return -1 // intact older project copy
		}
	}
	index := bytes.LastIndex(data, []byte(receiptPrefix))
	if index < 0 {
		return 0
	}
	receipt, closed := strings.CutSuffix(string(data[index+len(receiptPrefix):]), receiptSuffix)
	versionText, sha, split := strings.Cut(receipt, " ")
	version, err := strconv.Atoi(versionText)
	if !closed || !split || err != nil || versionText != strconv.Itoa(version) ||
		b.versions[version][name] != sha || digest(data[:index]) != sha {
		return 0
	}
	return version
}
