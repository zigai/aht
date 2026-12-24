package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/tools/githubapi"
)

const (
	requestTimeout   = 30 * time.Second
	maxMetadataBytes = 2 * 1024 * 1024
	stateArtifact    = "compatibility-release-state-v2"
	workflowPath     = ".github/workflows/compatibility-releases.yml"
	artifactPageSize = 100
	maxArtifactPages = 20
)

var exactNPMVersionPattern = regexp.MustCompile(
	`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`,
)

type releaseClient struct {
	http     *http.Client
	github   *githubapi.Client
	npmBase  string
	pypiBase string
}

type artifact struct {
	ID          int64 `json:"id"`
	Expired     bool  `json:"expired"`
	WorkflowRun struct {
		ID         int64  `json:"id"`
		HeadBranch string `json:"head_branch"`
	} `json:"workflow_run"`
}

func newReleaseClient(githubBase string, token string) *releaseClient {
	client := *http.DefaultClient
	client.Timeout = requestTimeout

	return &releaseClient{
		http:     &client,
		github:   githubapi.New(githubBase, token),
		npmBase:  "https://registry.npmjs.org",
		pypiBase: "https://pypi.org/pypi",
	}
}

func (c *releaseClient) get(ctx context.Context, target string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("User-Agent", "aht-compatibility")

	response, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", target, err)
	}

	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: GET %s: HTTP %d", errCompatibility, target, response.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxMetadataBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", target, err)
	}

	if len(body) > maxMetadataBytes {
		return nil, fmt.Errorf("%w: response from %s exceeds size limit", errCompatibility, target)
	}

	return body, nil
}

func (c *releaseClient) githubJSON(ctx context.Context, path string, destination any) error {
	if err := c.github.Get(ctx, path, destination); err != nil {
		return fmt.Errorf("%w: %w", errCompatibility, err)
	}

	return nil
}

func (c *releaseClient) githubDownload(ctx context.Context, path string) ([]byte, error) {
	body, err := c.github.Download(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errCompatibility, err)
	}

	return body, nil
}

func (c *releaseClient) getJSON(ctx context.Context, target string, destination any) error {
	body, err := c.get(ctx, target)
	if err != nil {
		return err
	}

	if err := json.Unmarshal(body, destination); err != nil {
		return fmt.Errorf("decode %s: %w", target, err)
	}

	return nil
}

func (c *releaseClient) latest(ctx context.Context, spec harnessSpec) (string, error) {
	var (
		version string
		err     error
	)

	switch spec.Source {
	case harness.DistributionNPM:
		version, err = c.npmVersion(ctx, spec)
	case harness.DistributionPyPI:
		version, err = c.pypiVersion(ctx, spec)
	case harness.DistributionGitHub:
		version, err = c.githubVersion(ctx, spec)
	case harness.DistributionChannel:
		var body []byte

		body, err = c.get(ctx, spec.URL)
		version = strings.TrimSpace(string(body))
	case harness.DistributionWeekly:
		err = fmt.Errorf("%w: weekly harness %s has no release feed", errCompatibility, spec.ID)
	default:
		err = fmt.Errorf("%w: no release source for %s", errCompatibility, spec.ID)
	}

	if err != nil {
		return "", err
	}

	if _, err := parseVersion(version); err != nil {
		return "", err
	}

	return version, nil
}

func (c *releaseClient) npmVersion(ctx context.Context, spec harnessSpec) (string, error) {
	var data struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := c.getJSON(
		ctx,
		c.npmBase+"/"+url.PathEscape(spec.Package)+"/latest",
		&data,
	); err != nil {
		return "", err
	}

	if data.Name != spec.Package {
		return "", fmt.Errorf("%w: npm package identity mismatch", errCompatibility)
	}

	return data.Version, nil
}

func (c *releaseClient) pypiVersion(ctx context.Context, spec harnessSpec) (string, error) {
	var data struct {
		Info struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"info"`
		URLs []struct {
			Yanked bool `json:"yanked"`
		} `json:"urls"`
	}
	if err := c.getJSON(ctx, c.pypiBase+"/"+spec.Package+"/json", &data); err != nil {
		return "", err
	}

	if data.Info.Name != spec.Package {
		return "", fmt.Errorf("%w: PyPI package identity mismatch", errCompatibility)
	}

	for _, file := range data.URLs {
		if !file.Yanked {
			return data.Info.Version, nil
		}
	}

	return "", fmt.Errorf("%w: no non-yanked distribution", errCompatibility)
}

// supported applies the integration cap to change checks. Release discovery uses
// latest directly so an upstream release beyond that cap remains visible.
func (c *releaseClient) supported(ctx context.Context, spec harnessSpec) (string, error) {
	version, err := c.latest(ctx, spec)
	if err != nil {
		return "", err
	}

	above, err := aboveMaximum(spec, version)
	if err != nil {
		return "", err
	}

	if above {
		return spec.MaxVersion, nil
	}

	return version, nil
}

func (c *releaseClient) githubVersion(ctx context.Context, spec harnessSpec) (string, error) {
	var data struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"assets"`
	}
	if err := c.githubJSON(ctx, "/repos/"+spec.Repo+"/releases/latest", &data); err != nil {
		return "", err
	}

	if data.Draft || data.Prerelease {
		return "", fmt.Errorf("%w: not a stable published release", errCompatibility)
	}

	for _, asset := range data.Assets {
		if asset.Name == spec.Asset && asset.State == "uploaded" {
			return data.TagName, nil
		}
	}

	return "", fmt.Errorf("%w: release is missing %s", errCompatibility, spec.Asset)
}

func (c *releaseClient) restoreState(
	ctx context.Context,
	repository string, branch string, runID string,
) (releaseState, error) {
	state := emptyState()
	if repository == "" || branch == "" {
		return state, fmt.Errorf(
			"%w: GITHUB_REPOSITORY and AHT_DEFAULT_BRANCH are required",
			errCompatibility,
		)
	}

	base := "/repos/" + repository + "/actions"

	restored, found, err := c.restoreArtifactState(ctx, base, stateArtifact, branch, runID)
	if err != nil || found {
		return restored, err
	}

	return state, nil
}

func (c *releaseClient) restoreArtifactState(
	ctx context.Context,
	base string, name string, branch string, runID string,
) (releaseState, bool, error) {
	state := emptyState()

	for page := 1; page <= maxArtifactPages; page++ {
		var data struct {
			Artifacts []artifact `json:"artifacts"`
		}

		target := base + "/artifacts?name=" + name + "&per_page=" + strconv.Itoa(
			artifactPageSize,
		) + "&page=" + strconv.Itoa(
			page,
		)
		if err := c.githubJSON(ctx, target, &data); err != nil {
			return state, false, err
		}

		if data.Artifacts == nil {
			return state, false, fmt.Errorf(
				"%w: invalid artifact listing; refusing to reset release history",
				errCompatibility,
			)
		}

		slices.SortFunc(data.Artifacts, func(a, b artifact) int {
			return cmp.Compare(b.ID, a.ID)
		})

		for _, item := range data.Artifacts {
			allowed, err := c.trustedArtifact(ctx, base, item, branch, runID)
			if err != nil {
				return state, false, err
			}

			if !allowed {
				continue
			}

			body, err := c.githubDownload(
				ctx,
				base+"/artifacts/"+strconv.FormatInt(item.ID, 10)+"/zip",
			)
			if err != nil {
				return state, false, err
			}

			restored, err := decodeStateArchive(body)

			return restored, true, err
		}

		if len(data.Artifacts) < artifactPageSize {
			return state, false, nil
		}
	}

	return state, false, fmt.Errorf(
		"%w: no usable state within artifact search limit",
		errCompatibility,
	)
}

func (c *releaseClient) trustedArtifact(
	ctx context.Context,
	base string,
	item artifact,
	branch string, runID string,
) (bool, error) {
	if item.Expired || item.WorkflowRun.HeadBranch != branch ||
		strconv.FormatInt(item.WorkflowRun.ID, 10) == runID {
		return false, nil
	}

	var details struct {
		Path  string `json:"path"`
		Event string `json:"event"`
	}
	if err := c.githubJSON(
		ctx,
		base+"/runs/"+strconv.FormatInt(item.WorkflowRun.ID, 10),
		&details,
	); err != nil {
		return false, err
	}

	return details.Path == workflowPath &&
		(details.Event == "schedule" || details.Event == "workflow_dispatch"), nil
}

func (c *releaseClient) npmDependencyDate(
	ctx context.Context,
	spec harnessSpec,
	version string,
) (time.Time, error) {
	var manifest struct {
		Name                 string            `json:"name"`
		Dependencies         map[string]string `json:"dependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"` //nolint:tagliatelle // npm registry field.
	}
	if err := c.getJSON(
		ctx,
		c.npmBase+"/"+url.PathEscape(spec.Package)+"/"+url.PathEscape(version),
		&manifest,
	); err != nil {
		return time.Time{}, err
	}

	if manifest.Name != spec.Package {
		return time.Time{}, fmt.Errorf("%w: npm package identity mismatch", errCompatibility)
	}

	date, err := c.npmPublishTime(ctx, spec.Package, version)
	if err != nil {
		return time.Time{}, err
	}

	// Platform binaries are pinned exactly and are often published minutes after
	// the release, so the date has to include them.
	for name, requested := range mergedDependencies(manifest.Dependencies, manifest.OptionalDependencies) {
		target, pinned, ok := exactNPMDependency(name, requested)
		if !ok {
			continue
		}

		published, err := c.npmPublishTime(ctx, target, pinned)
		if err != nil {
			return time.Time{}, err
		}

		if published.After(date) {
			date = published
		}
	}

	return date, nil
}

func mergedDependencies(groups ...map[string]string) map[string]string {
	merged := map[string]string{}
	for _, group := range groups {
		maps.Copy(merged, group)
	}

	return merged
}

func exactNPMDependency(name string, requested string) (string, string, bool) {
	if alias, ok := strings.CutPrefix(requested, "npm:"); ok {
		separator := strings.LastIndex(alias, "@")
		if separator <= 0 {
			return "", "", false
		}

		name, requested = alias[:separator], alias[separator+1:]
	}

	return name, requested, exactNPMVersionPattern.MatchString(requested)
}

func (c *releaseClient) npmPublishTime(
	ctx context.Context,
	name string,
	version string,
) (time.Time, error) {
	target := c.npmBase + "/" + url.PathEscape(name)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("User-Agent", "aht-compatibility")

	response, err := c.http.Do(req)
	if err != nil {
		return time.Time{}, fmt.Errorf("fetch %s: %w", target, err)
	}

	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != http.StatusOK {
		return time.Time{}, fmt.Errorf(
			"%w: GET %s: HTTP %d",
			errCompatibility,
			target,
			response.StatusCode,
		)
	}

	times, err := decodePackumentTimes(response.Body)
	if err != nil {
		return time.Time{}, fmt.Errorf("decode %s: %w", target, err)
	}

	var published time.Time
	if err := json.Unmarshal(times[version], &published); err != nil || published.IsZero() {
		return time.Time{}, fmt.Errorf(
			"%w: %s@%s has no publish time",
			errCompatibility,
			name,
			version,
		)
	}

	return published, nil
}

func decodePackumentTimes(body io.Reader) (map[string]json.RawMessage, error) {
	// A full packument can hold tens of megabytes of manifests, so only the time map is kept.
	decoder := json.NewDecoder(body)
	if _, err := decoder.Token(); err != nil {
		return nil, fmt.Errorf("read packument start: %w", err)
	}

	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("read packument field: %w", err)
		}

		if key != "time" {
			var skipped json.RawMessage
			if err := decoder.Decode(&skipped); err != nil {
				return nil, fmt.Errorf("skip packument field %v: %w", key, err)
			}

			continue
		}

		var times map[string]json.RawMessage
		if err := decoder.Decode(&times); err != nil {
			return nil, fmt.Errorf("read packument times: %w", err)
		}

		return times, nil
	}

	return nil, fmt.Errorf("%w: packument has no publish times", errCompatibility)
}
