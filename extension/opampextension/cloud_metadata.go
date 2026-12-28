// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package opampextension // import "github.com/open-telemetry/opentelemetry-collector-contrib/extension/opampextension"

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	ec2detector "go.opentelemetry.io/contrib/detectors/aws/ec2/v2"
	ecsdetector "go.opentelemetry.io/contrib/detectors/aws/ecs"
	"go.opentelemetry.io/contrib/detectors/azure/azurevm"
	gcpdetector "go.opentelemetry.io/contrib/detectors/gcp"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.uber.org/zap"
)

const (
	defaultCloudMetadataRefreshInterval = 5 * time.Minute
	// cloudMetadataDetectorTimeout bounds each detector run. Detectors run in
	// parallel, so it also bounds a whole detection, including the one done
	// when the extension starts.
	cloudMetadataDetectorTimeout = 3 * time.Second
	// cloudMetadataWaitGrace is how much longer than cloudMetadataDetectorTimeout
	// a detection waits, in case a detector doesn't respect its context.
	cloudMetadataWaitGrace = time.Second

	// cloudMetadataInitialRetryInterval is the first delay before detecting again
	// when nothing was detected yet, e.g. because the metadata service wasn't
	// ready at boot. It doubles on each retry, up to the refresh interval.
	cloudMetadataInitialRetryInterval = 10 * time.Second

	ec2TagPrefix   = "ec2.tag."
	azureTagPrefix = "azure.tag."
)

type namedDetector struct {
	name     string
	detector resource.Detector
}

// cloudMetadataDetector runs the configured OpenTelemetry Go SDK resource
// detectors and remembers each detector's last successful result.
type cloudMetadataDetector struct {
	refreshInterval time.Duration
	detectorTimeout time.Duration
	waitGrace       time.Duration
	detectors       []namedDetector
	lastKnown       map[string]map[string]string
	// detected is set once any detector has returned attributes.
	detected bool
	// tagPatterns holds the selected tag keys of each configured detector that
	// supports tags, by tag attribute prefix.
	tagPatterns map[string][]*regexp.Regexp
	// ec2TagsAvailable checks whether EC2 instance tags can be read from IMDS.
	// Set only when EC2 tags are configured.
	ec2TagsAvailable func(context.Context) error
}

func newCloudMetadataDetector(cfg *CloudMetadata) (*cloudMetadataDetector, error) {
	if cfg == nil {
		return nil, nil
	}
	d := &cloudMetadataDetector{
		refreshInterval: cfg.RefreshInterval,
		detectorTimeout: cloudMetadataDetectorTimeout,
		waitGrace:       cloudMetadataWaitGrace,
		lastKnown:       map[string]map[string]string{},
		tagPatterns:     map[string][]*regexp.Regexp{},
	}
	if d.refreshInterval == 0 {
		d.refreshInterval = defaultCloudMetadataRefreshInterval
	}

	ec2Tags, err := compileRegexes(cfg.EC2.Tags)
	if err != nil {
		return nil, err
	}
	azureTags, err := compileRegexes(cfg.Azure.Tags)
	if err != nil {
		return nil, err
	}

	for _, name := range cfg.Detectors {
		var det resource.Detector
		switch name {
		case "ec2":
			d.tagPatterns[ec2TagPrefix] = ec2Tags
			var opts []ec2detector.Option
			if len(ec2Tags) > 0 {
				opts = append(opts, ec2detector.WithIMDSTags(ec2Tags...))
				d.ec2TagsAvailable = imdsTagsAvailable
			}
			det = ec2detector.NewResourceDetectorWithOptions(opts...)
		case "ecs":
			det = ecsdetector.NewResourceDetector()
		case "azure":
			d.tagPatterns[azureTagPrefix] = azureTags
			var opts []azurevm.Option
			if len(azureTags) > 0 {
				opts = append(opts, azurevm.WithTagKeyFilter(func(key string) bool { return matchesAny(azureTags, key) }))
			}
			det = azurevm.NewResourceDetector(opts...)
		case "gcp":
			det = gcpdetector.NewDetector()
		default:
			return nil, fmt.Errorf("unsupported cloud metadata detector %q", name)
		}
		d.detectors = append(d.detectors, namedDetector{name: name, detector: det})
	}
	return d, nil
}

// seedTags takes the selected tags found in the Collector's resource attributes
// as the last known tags. The Supervisor copies reported attributes into the
// Collector's resource, so these are the tags reported before a restart. They
// are kept while tags can't be read, and dropped once they are really gone.
func (d *cloudMetadataDetector) seedTags(resourceAttrs map[string]string) {
	for detector, prefix := range map[string]string{"ec2": ec2TagPrefix, "azure": azureTagPrefix} {
		for k, v := range resourceAttrs {
			key, ok := strings.CutPrefix(k, prefix)
			if !ok || !matchesAny(d.tagPatterns[prefix], key) {
				continue
			}
			if d.lastKnown[detector] == nil {
				d.lastKnown[detector] = map[string]string{}
			}
			d.lastKnown[detector][k] = v
		}
	}
}

// ownsAttribute reports whether key is a tag attribute of a configured
// detector, so that any copy of it in the resource attributes may be stale.
func (d *cloudMetadataDetector) ownsAttribute(key string) bool {
	if d == nil {
		return false
	}
	for prefix := range d.tagPatterns {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func compileRegexes(exprs []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(exprs))
	for _, expr := range exprs {
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("invalid tag regular expression %q: %w", expr, err)
		}
		out = append(out, re)
	}
	return out, nil
}

func matchesAny(res []*regexp.Regexp, s string) bool {
	return slices.ContainsFunc(res, func(re *regexp.Regexp) bool { return re.MatchString(s) })
}

// detectResult is the outcome of one detector run.
type detectResult struct {
	index int
	attrs map[string]string
	err   error
}

// detectProblems are the problems found by one detection. warn holds problems
// worth a warning: a detector that worked before and now fails, or a partial
// result. debug holds failures of detectors that never returned anything,
// which is expected for platforms the Collector isn't running on.
type detectProblems struct {
	warn  error
	debug error
}

// detect runs all detectors in parallel, each with its own timeout, and merges
// their attributes in the configured order (later detectors win). It waits at
// most detectorTimeout plus waitGrace, even if a detector ignores its context;
// a detector that hasn't returned by then is treated as failed.
//
// A detector's last known attributes are kept when it fails, when it returns
// nothing after having returned attributes before (the SDK detectors report an
// unreachable metadata service as an empty result without an error), and for
// the attributes missing from a partial result. EC2 tags are also kept when
// they disappear while instance metadata tags can't be read, because that
// usually means tag access was turned off, not that the tags were removed.
// So a temporary metadata outage doesn't change the reported attributes, while
// attributes that are really gone (e.g. a removed tag) are dropped.
func (d *cloudMetadataDetector) detect(ctx context.Context) (map[string]string, detectProblems) {
	// Buffered, so detectors that return after the wait ends don't block.
	resultsCh := make(chan detectResult, len(d.detectors))
	for i, nd := range d.detectors {
		go func() {
			detectCtx, cancel := context.WithTimeout(ctx, d.detectorTimeout)
			defer cancel()
			res, err := nd.detector.Detect(detectCtx)
			attrs := map[string]string{}
			if res != nil {
				for iter := res.Iter(); iter.Next(); {
					kv := iter.Attribute()
					// Non-string values (e.g. slices) are flattened to their string form.
					attrs[string(kv.Key)] = kv.Value.String()
				}
			}
			resultsCh <- detectResult{index: i, attrs: attrs, err: err}
		}()
	}

	results := make([]detectResult, len(d.detectors))
	received := make([]bool, len(d.detectors))
	waitTimer := time.NewTimer(d.detectorTimeout + d.waitGrace)
	defer waitTimer.Stop()
wait:
	for range d.detectors {
		select {
		case r := <-resultsCh:
			results[r.index], received[r.index] = r, true
		case <-waitTimer.C:
			break wait
		case <-ctx.Done():
			break wait
		}
	}
	for i := range results {
		if !received[i] {
			results[i] = detectResult{index: i, err: fmt.Errorf("did not return within %s", d.detectorTimeout+d.waitGrace)}
		}
	}

	merged := map[string]string{}
	var warnErrs, debugErrs []error
	for i, nd := range d.detectors {
		r, last := results[i], d.lastKnown[nd.name]
		switch {
		case r.err != nil && !errors.Is(r.err, resource.ErrPartialResource):
			err := fmt.Errorf("%s detector: %w", nd.name, r.err)
			if len(last) == 0 {
				debugErrs = append(debugErrs, err)
			} else {
				warnErrs = append(warnErrs, err)
			}
			maps.Copy(merged, last)
			continue
		case r.err != nil:
			// Partial result: keep the last known values of what's missing.
			warnErrs = append(warnErrs, fmt.Errorf("%s detector: %w", nd.name, r.err))
			attrs := maps.Clone(last)
			if attrs == nil {
				attrs = map[string]string{}
			}
			maps.Copy(attrs, r.attrs)
			r.attrs = attrs
		case len(r.attrs) == 0 && len(last) > 0:
			warnErrs = append(warnErrs, fmt.Errorf("%s detector returned no attributes, its metadata is likely unavailable", nd.name))
			maps.Copy(merged, last)
			continue
		case len(r.attrs) == 0:
			debugErrs = append(debugErrs, fmt.Errorf("%s detector returned no attributes", nd.name))
			continue
		case nd.name == "ec2" && d.ec2TagsAvailable != nil && hasKeyWithPrefix(last, ec2TagPrefix) && !hasKeyWithPrefix(r.attrs, ec2TagPrefix):
			if err := d.checkEC2Tags(ctx); err != nil {
				warnErrs = append(warnErrs, fmt.Errorf("ec2 detector returned no tags and instance metadata tags can't be read, keeping the last known tags: %w", err))
				for k, v := range last {
					if strings.HasPrefix(k, ec2TagPrefix) {
						r.attrs[k] = v
					}
				}
			}
		}
		d.detected = true
		d.lastKnown[nd.name] = r.attrs
		maps.Copy(merged, r.attrs)
	}
	return merged, detectProblems{warn: errors.Join(warnErrs...), debug: errors.Join(debugErrs...)}
}

func (d *cloudMetadataDetector) checkEC2Tags(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(ctx, d.detectorTimeout)
	defer cancel()
	return d.ec2TagsAvailable(checkCtx)
}

func hasKeyWithPrefix(m map[string]string, prefix string) bool {
	for k := range m {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

// imdsTagsAvailable reports whether the instance metadata service serves
// instance tags. It returns an error when tag access is turned off (IMDS
// answers 404) or IMDS can't be reached.
func imdsTagsAvailable(ctx context.Context) error {
	out, err := imds.New(imds.Options{}).GetMetadata(ctx, &imds.GetMetadataInput{Path: "tags/instance"})
	if err != nil {
		return err
	}
	return out.Content.Close()
}

// detectCloudMetadata detects cloud metadata and reports whether it differs
// from the attributes currently reported. It doesn't change what is reported.
func (o *opampAgent) detectCloudMetadata(ctx context.Context) (map[string]string, bool) {
	attrs, problems := o.cloudMetadata.detect(ctx)
	if problems.warn != nil {
		o.logger.Warn("Some cloud metadata could not be detected, using the last known attributes", zap.Error(problems.warn))
	}
	if problems.debug != nil {
		o.logger.Debug("Cloud metadata detectors found nothing, the Collector is likely not running on these platforms", zap.Error(problems.debug))
	}
	o.descriptionMu.Lock()
	defer o.descriptionMu.Unlock()
	return attrs, !maps.Equal(attrs, o.cloudAttrs)
}

// runCloudMetadataRefresh periodically re-detects cloud metadata and sends an
// updated agent description when it changes. Until something is detected for the
// first time, it retries sooner. It returns when ctx is done.
func (o *opampAgent) runCloudMetadataRefresh(ctx context.Context) {
	defer o.cloudMetadataWg.Done()
	retryInterval := cloudMetadataInitialRetryInterval
	for {
		interval := o.cloudMetadata.refreshInterval
		if !o.cloudMetadata.detected && retryInterval < interval {
			interval = retryInterval
			retryInterval *= 2
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
			attrs, changed := o.detectCloudMetadata(ctx)
			if !changed {
				continue
			}
			if err := o.setCloudAttributes(attrs); err != nil {
				o.logger.Error("Failed to send updated agent description, will retry", zap.Error(err))
				continue
			}
			o.logger.Debug("Cloud metadata attributes changed", zap.Any("attributes", attrs))
		}
	}
}
