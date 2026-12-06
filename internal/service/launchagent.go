package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	launchdLabel  = "com.contribyard.shipit"
	agentFile     = launchdLabel + ".plist"
	agentArgument = "--launchd-identity="
)

type launchAgent struct {
	arguments  []string
	runtimeDir string
	identity   string
}

func renderLaunchAgent(path string, paths DaemonPaths) (launchAgent, []byte, error) {
	parts := []string{paths.Executable, paths.ConfigDir, paths.DataDir, paths.RuntimeDir}
	for _, part := range parts {
		if !filepath.IsAbs(part) || !utf8.ValidString(part) {
			return launchAgent{}, nil, ErrPath
		}
	}
	for i, part := range parts {
		// Do not accept characters the legacy launchctl observation cannot
		// represent unambiguously, even when XML could store them.
		if strings.ContainsAny(part, "\"\\") || strings.ContainsFunc(part, func(r rune) bool {
			return asciiControl(r) || unicodeNoncharacter(r)
		}) {
			if i == 0 {
				return launchAgent{}, nil, ErrExecutable
			}
			return launchAgent{}, nil, ErrPath
		}
	}

	identity := fmt.Sprintf("%x", sha256.Sum256([]byte("shipit-launch-agent-v1\x00"+path+"\x00"+strings.Join(parts, "\x00"))))
	agent := launchAgent{
		arguments: []string{paths.Executable, "--config-dir", paths.ConfigDir, "--data-dir", paths.DataDir,
			"--runtime-dir", paths.RuntimeDir, "daemon", agentArgument + identity},
		runtimeDir: paths.RuntimeDir,
		identity:   identity,
	}
	var data bytes.Buffer
	data.WriteString(xml.Header)
	data.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Shipit managed LaunchAgent v1 -->
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>com.contribyard.shipit</string>
	<key>LimitLoadToSessionType</key>
	<string>Aqua</string>
	<key>Program</key>
`)
	writeString := func(indent, value string) {
		data.WriteString(indent + "<string>")
		_ = xml.EscapeText(&data, []byte(value))
		data.WriteString("</string>\n")
	}
	writeString("\t", paths.Executable)
	data.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, arg := range agent.arguments {
		writeString("\t\t", arg)
	}
	data.WriteString("\t</array>\n</dict>\n</plist>\n")
	if data.Len() > maxUnit {
		return launchAgent{}, nil, ErrPath
	}
	return agent, data.Bytes(), nil
}

func parseLaunchAgent(path string, data []byte) (launchAgent, error) {
	var plist struct {
		XMLName   xml.Name `xml:"plist"`
		Arguments []string `xml:"dict>array>string"`
	}
	if xml.Unmarshal(data, &plist) != nil || len(plist.Arguments) != 9 {
		return launchAgent{}, ErrConflict
	}
	args := plist.Arguments
	agent, canonical, err := renderLaunchAgent(path, DaemonPaths{args[0], args[2], args[4], args[6]})
	if err != nil || !bytes.Equal(data, canonical) {
		return launchAgent{}, ErrConflict
	}
	return agent, nil
}
