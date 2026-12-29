package build

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/companionapi"
)

const (
	// MinAndroidVersionCode and MaxAndroidVersionCode bound android:versionCode
	// to Android / Google Play's legal positive int32 range.
	MinAndroidVersionCode = 1
	MaxAndroidVersionCode = 2_100_000_000
)

// MobileIdentity identifies the Android companion.
type MobileIdentity struct {
	Channel     string
	Slug        string
	DisplayName string
	PackageName string
	Icon        string
}

// MobileIdentityOf returns the Android identity for the stable release.
// The rehearsal channel "test" never participates in mobile builds.
func MobileIdentityOf(channel string) (MobileIdentity, error) {
	_, ok := companionapi.NormalizeChannel(channel)
	if !ok {
		return MobileIdentity{}, fmt.Errorf("unsupported mobile channel %q (expected stable)", channel)
	}

	return MobileIdentity{
		Channel:     companionapi.ChannelStable,
		Slug:        "trace",
		DisplayName: "TRACE",
		PackageName: companionapi.AndroidPackageStable,
		Icon:        "../../assets/icon.png",
	}, nil
}

// NormalizeMobileABI validates the -abi flag for `tools/package -mobile` and
// returns the MyGo -platform value ("android", "android/arm64", "android/amd64",
// or "android/arm") and the expected Android ABI name ("" when building all).
func NormalizeMobileABI(raw string) (platformArg string, expectedAndroidABI string, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "all":
		return "android", "", nil
	case "arm64", "arm64-v8a":
		return "android/arm64", "arm64-v8a", nil
	case "amd64", "x86_64":
		return "android/amd64", "x86_64", nil
	case "arm", "armeabi-v7a":
		return "android/arm", "armeabi-v7a", nil
	default:
		return "", "", fmt.Errorf("unsupported -abi %q (expected all, arm64, amd64, or arm)", raw)
	}
}

// MobileVersionCode encodes major.minor.patch as an Android versionCode.
func MobileVersionCode(version string) (int, error) {
	core := strings.TrimSpace(version)
	core = strings.TrimPrefix(core, "v")
	if idx := strings.IndexAny(core, "-+"); idx >= 0 {
		core = core[:idx]
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return 0, fmt.Errorf("stable version %q must be major.minor.patch", version)
	}
	nums := make([]int64, 3)
	for i, p := range parts {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("stable version %q has invalid numeric component %q", version, p)
		}
		nums[i] = n
	}
	if nums[1] >= 1000 || nums[2] >= 1000 {
		return 0, fmt.Errorf("stable version %q exceeds minor/patch limit (< 1000)", version)
	}
	code64 := nums[0]*1_000_000 + nums[1]*1_000 + nums[2]
	if code64 < MinAndroidVersionCode || code64 > MaxAndroidVersionCode {
		return 0, fmt.Errorf("computed stable versionCode %d is out of Android range [%d, %d]", code64, MinAndroidVersionCode, MaxAndroidVersionCode)
	}
	return int(code64), nil
}

// MobileLDFlags builds the MYGO_LDFLAGS string injecting main.channel and
// main.version into cmd/trace-mobile/main.go.
func MobileLDFlags(version string) string {
	quote := func(v string) string {
		if strings.ContainsAny(v, " \t\"'") {
			return strconv.Quote(v)
		}
		return v
	}
	flags := strings.TrimSpace(fmt.Sprintf("-X main.channel=%s -X main.version=%s", companionapi.ChannelStable, quote(strings.TrimSpace(version))))
	if repositoryName.MatchString(Repository) {
		flags += " -X trace.invalid/trace/cmd/trace-mobile/internal/app.githubReleasesURL=https://github.com/" + Repository + "/releases"
	}
	return flags
}

// MobileChannelConfig produces a temporary cmd/trace-mobile/mygo.json with the
// channel's Android package name, display name, icon, explicit monotonic
// android.versionCode, output directory, and merged resource files (including
// LICENSE and THIRD-PARTY-NOTICES.txt).
func MobileChannelConfig(base []byte, channel, version string, versionCode int, out string, extraResources []string) ([]byte, error) {
	id, err := MobileIdentityOf(channel)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(version) == "" {
		return nil, errors.New("mobile version must not be empty")
	}
	if versionCode < MinAndroidVersionCode || versionCode > MaxAndroidVersionCode {
		return nil, fmt.Errorf("android.versionCode %d is out of range [%d, %d]", versionCode, MinAndroidVersionCode, MaxAndroidVersionCode)
	}

	var cfg map[string]any
	if err := json.Unmarshal(base, &cfg); err != nil {
		return nil, fmt.Errorf("parse mobile mygo.json: %w", err)
	}

	cfg["name"] = id.DisplayName
	cfg["slug"] = id.Slug
	cfg["identifier"] = id.PackageName
	cfg["version"] = strings.TrimSpace(version)
	cfg["icon"] = id.Icon
	cfg["publisher"] = Publisher
	cfg["copyright"] = Copyright
	cfg["license"] = License
	if strings.TrimSpace(out) != "" {
		cfg["out"] = out
	}
	if merged := mergeResources(cfg["resources"], extraResources); len(merged) > 0 {
		cfg["resources"] = merged
	}

	androidCfg, _ := cfg["android"].(map[string]any)
	if androidCfg == nil {
		androidCfg = map[string]any{}
	}
	androidCfg["versionCode"] = versionCode
	if _, ok := androidCfg["minSdk"]; !ok {
		androidCfg["minSdk"] = 26
	}
	delete(androidCfg, "identifier")
	cfg["android"] = androidCfg

	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// MobileVersionFile formats VERSION.txt for dist/trace-mobile/<channel>/.
func MobileVersionFile(info Info, versionCode int, packageName string, abis []string, certSHA256 string) string {
	return fmt.Sprintf(
		"version=%s\nversion_code=%d\nchannel=%s\npackage=%s\ncommit=%s\nbuilt_at=%s\nos=android\nabis=%s\ncert_sha256=%s\n",
		info.Version,
		versionCode,
		info.Channel,
		packageName,
		info.Commit,
		info.BuildTime,
		strings.Join(abis, ","),
		certSHA256,
	)
}

// MygoBuildAndroid invokes `go tool mygo build -platform <platform> -o <out>`
// inside mobileDir with MYGO_LDFLAGS carrying main.channel and main.version.
// Unlike desktop Windows builds, Android c-shared Go builds require cgo (which
// MyGo configures per-ABI with NDK clang), so CGO_ENABLED is not forced to 0.
func MygoBuildAndroid(mobileDir, out, platform, ldflags string, extraEnv []string) (string, error) {
	cmd := exec.Command("go", "tool", "mygo", "build", "-platform", platform, "-o", out)
	cmd.Dir = mobileDir
	cmdEnv := CleanGitEnv(os.Environ())
	cmdEnv = UnsetEnvVar(cmdEnv, "CGO_ENABLED")
	cmdEnv = UnsetEnvVar(cmdEnv, "GOOS")
	cmdEnv = UnsetEnvVar(cmdEnv, "GOARCH")
	cmdEnv = SetEnvVar(cmdEnv, "GOFLAGS", "-buildvcs=false")
	cmdEnv = SetEnvVar(cmdEnv, "MYGO_LDFLAGS", ldflags)
	for _, kv := range extraEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			cmdEnv = SetEnvVar(cmdEnv, k, v)
		}
	}
	cmd.Env = cmdEnv
	appdirs.SetSubprocessQuiet(cmd)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return buf.String(), fmt.Errorf("mygo build (%s) failed: %w\n%s", platform, err, buf.String())
	}
	return buf.String(), nil
}
