// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package opampextension

import (
	"context"
	"errors"
	"os"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-telemetry/opamp-go/client"
	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/extension/extensiontest"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
)

// fakeDetector is a resource.Detector returning fixed attributes and/or an error.
// Use set to change it while a refresh loop is running.
type fakeDetector struct {
	mu    sync.Mutex
	attrs map[string]string
	err   error
}

func (f *fakeDetector) set(attrs map[string]string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attrs, f.err = attrs, err
}

func (f *fakeDetector) Detect(context.Context) (*resource.Resource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil && !errors.Is(f.err, resource.ErrPartialResource) {
		return nil, f.err
	}
	kvs := make([]attribute.KeyValue, 0, len(f.attrs))
	for k, v := range f.attrs {
		kvs = append(kvs, attribute.String(k, v))
	}
	return resource.NewSchemaless(kvs...), f.err
}

// blockingDetector simulates a metadata endpoint that never answers.
type blockingDetector struct{}

func (blockingDetector) Detect(ctx context.Context) (*resource.Resource, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// ignoringDetector simulates a detector that doesn't respect its context. It
// returns once release is closed.
type ignoringDetector struct{ release chan struct{} }

func (d ignoringDetector) Detect(context.Context) (*resource.Resource, error) {
	<-d.release
	return resource.Empty(), nil
}

// stubOpAMPClient records agent descriptions and can fail to accept them.
type stubOpAMPClient struct {
	client.OpAMPClient
	mu      sync.Mutex
	err     error
	last    *protobufs.AgentDescription
	stopped bool
	// afterStop is set when a description arrives after Stop.
	afterStop bool
}

func (s *stubOpAMPClient) SetAgentDescription(d *protobufs.AgentDescription) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		s.afterStop = true
		return errors.New("SetAgentDescription called after Stop")
	}
	if s.err != nil {
		return s.err
	}
	s.last = d
	return nil
}

func (s *stubOpAMPClient) lastDescription() *protobufs.AgentDescription {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (*stubOpAMPClient) SetCapabilities(*protobufs.AgentCapabilities) error { return nil }

func (*stubOpAMPClient) SetAvailableComponents(*protobufs.AvailableComponents) error { return nil }

func (*stubOpAMPClient) Start(context.Context, types.StartSettings) error { return nil }

func (s *stubOpAMPClient) Stop(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	return nil
}

func newTestDetector(named ...namedDetector) *cloudMetadataDetector {
	return &cloudMetadataDetector{detectors: named, refreshInterval: time.Hour, detectorTimeout: time.Second, waitGrace: time.Second, lastKnown: map[string]map[string]string{}}
}

func TestCloudMetadataDetectMergesDetectors(t *testing.T) {
	ec2 := &fakeDetector{attrs: map[string]string{
		"cloud.provider":      "aws",
		"cloud.region":        "eu-west-1",
		"host.id":             "i-0123456789abcdef0",
		"ec2.tag.Environment": "staging",
	}}
	ecs := &fakeDetector{attrs: map[string]string{"aws.ecs.cluster.arn": "arn:aws:ecs:eu-west-1:1:cluster/c"}}
	d := newTestDetector(namedDetector{"ec2", ec2}, namedDetector{"ecs", ecs})

	attrs, problems := d.detect(t.Context())
	require.NoError(t, problems.warn)
	assert.Equal(t, map[string]string{
		"cloud.provider":      "aws",
		"cloud.region":        "eu-west-1",
		"host.id":             "i-0123456789abcdef0",
		"ec2.tag.Environment": "staging",
		"aws.ecs.cluster.arn": "arn:aws:ecs:eu-west-1:1:cluster/c",
	}, attrs)
}

func TestCloudMetadataDetectFailingDetectorKeepsItsLastKnown(t *testing.T) {
	ec2 := &fakeDetector{attrs: map[string]string{"ec2.tag.Environment": "staging"}}
	gcp := &fakeDetector{attrs: map[string]string{"cloud.provider": "gcp"}}
	d := newTestDetector(namedDetector{"ec2", ec2}, namedDetector{"gcp", gcp})
	_, problems := d.detect(t.Context())
	require.NoError(t, problems.warn)

	ec2.err = errors.New("imds unavailable")
	gcp.attrs = map[string]string{"cloud.provider": "gcp", "cloud.region": "us-central1"}

	attrs, problems := d.detect(t.Context())
	assert.ErrorContains(t, problems.warn, "ec2 detector: imds unavailable")
	assert.Equal(t, "staging", attrs["ec2.tag.Environment"], "failed detector keeps its last known attributes")
	assert.Equal(t, "us-central1", attrs["cloud.region"], "other detectors still update")
}

func TestCloudMetadataDetectEmptyResultAfterValuesIsAnOutage(t *testing.T) {
	ec2 := &fakeDetector{attrs: map[string]string{"cloud.provider": "aws", "ec2.tag.Environment": "staging"}}
	d := newTestDetector(namedDetector{"ec2", ec2})
	_, problems := d.detect(t.Context())
	require.NoError(t, problems.warn)

	// The SDK detectors report an unreachable metadata service as (resource.Empty(), nil).
	ec2.attrs = nil
	attrs, problems := d.detect(t.Context())
	assert.ErrorContains(t, problems.warn, "ec2 detector returned no attributes")
	assert.Equal(t, map[string]string{"cloud.provider": "aws", "ec2.tag.Environment": "staging"}, attrs)
}

func TestCloudMetadataDetectEmptyResultOnOtherPlatformsIsFine(t *testing.T) {
	// A detector for a platform the Collector isn't running on never reports anything.
	d := newTestDetector(namedDetector{"azure", &fakeDetector{}})
	attrs, problems := d.detect(t.Context())
	require.NoError(t, problems.warn)
	assert.ErrorContains(t, problems.debug, "azure detector returned no attributes")
	assert.Empty(t, attrs)
}

func TestCloudMetadataDetectPartialResultKeepsMissingAttributes(t *testing.T) {
	ec2 := &fakeDetector{attrs: map[string]string{"cloud.region": "eu-west-1", "ec2.tag.Environment": "staging"}}
	d := newTestDetector(namedDetector{"ec2", ec2})
	_, problems := d.detect(t.Context())
	require.NoError(t, problems.warn)

	// Only the tag requests failed: the identity is reported, the tags are missing.
	ec2.attrs = map[string]string{"cloud.region": "eu-west-1"}
	ec2.err = resource.ErrPartialResource
	attrs, problems := d.detect(t.Context())
	assert.ErrorIs(t, problems.warn, resource.ErrPartialResource, "a partial result is reported, not silently accepted")
	assert.Equal(t, map[string]string{"cloud.region": "eu-west-1", "ec2.tag.Environment": "staging"}, attrs)
}

func TestCloudMetadataDetectRemovedTagIsDropped(t *testing.T) {
	ec2 := &fakeDetector{attrs: map[string]string{"cloud.region": "eu-west-1", "ec2.tag.Environment": "staging"}}
	d := newTestDetector(namedDetector{"ec2", ec2})
	_, problems := d.detect(t.Context())
	require.NoError(t, problems.warn)

	ec2.attrs = map[string]string{"cloud.region": "eu-west-1"}
	attrs, problems := d.detect(t.Context())
	require.NoError(t, problems.warn)
	assert.Equal(t, map[string]string{"cloud.region": "eu-west-1"}, attrs)
}

func TestCloudMetadataDetectSlowDetectorDoesNotBlockOthers(t *testing.T) {
	gcp := &fakeDetector{attrs: map[string]string{"cloud.provider": "gcp"}}
	d := newTestDetector(namedDetector{"azure", blockingDetector{}}, namedDetector{"gcp", gcp})
	d.detectorTimeout = 50 * time.Millisecond

	start := time.Now()
	attrs, problems := d.detect(t.Context())
	assert.Less(t, time.Since(start), time.Second, "detectors run in parallel with their own timeout")
	assert.ErrorIs(t, problems.debug, context.DeadlineExceeded)
	assert.NoError(t, problems.warn, "a detector that never returned anything is not a warning")
	assert.Equal(t, map[string]string{"cloud.provider": "gcp"}, attrs)
}

func TestCloudMetadataDetectDetectorIgnoringContextIsBounded(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	gcp := &fakeDetector{attrs: map[string]string{"cloud.provider": "gcp"}}
	d := newTestDetector(namedDetector{"azure", ignoringDetector{release: release}}, namedDetector{"gcp", gcp})
	d.detectorTimeout = 50 * time.Millisecond
	d.waitGrace = 50 * time.Millisecond

	start := time.Now()
	attrs, problems := d.detect(t.Context())
	assert.Less(t, time.Since(start), time.Second, "detection doesn't wait for a detector that ignores its context")
	assert.ErrorContains(t, problems.debug, "azure detector: did not return within")
	assert.Equal(t, map[string]string{"cloud.provider": "gcp"}, attrs)
}

func TestCloudMetadataDetectNeverWorkedDetectorIsDebug(t *testing.T) {
	d := newTestDetector(namedDetector{"gcp", &fakeDetector{err: errors.New("not on GCE")}})
	_, problems := d.detect(t.Context())
	assert.NoError(t, problems.warn, "no warning on every refresh for a platform the Collector isn't on")
	assert.ErrorContains(t, problems.debug, "gcp detector: not on GCE")
}

func TestCloudMetadataDetectEC2TagsKeptWhenIMDSTagsUnavailable(t *testing.T) {
	ec2 := &fakeDetector{attrs: map[string]string{"cloud.region": "eu-west-1", "ec2.tag.Environment": "staging"}}
	d := newTestDetector(namedDetector{"ec2", ec2})
	d.ec2TagsAvailable = func(context.Context) error { return nil }
	_, problems := d.detect(t.Context())
	require.NoError(t, problems.warn)

	// Instance metadata tags turned off: the detector returns a complete result
	// without tags (IMDS answers 404, which the detector ignores).
	ec2.attrs = map[string]string{"cloud.region": "eu-west-1"}
	d.ec2TagsAvailable = func(context.Context) error { return errors.New("404 not found") }
	attrs, problems := d.detect(t.Context())
	assert.ErrorContains(t, problems.warn, "keeping the last known tags")
	assert.Equal(t, map[string]string{"cloud.region": "eu-west-1", "ec2.tag.Environment": "staging"}, attrs)

	// Still off on the next refresh: the tags are still kept.
	attrs, _ = d.detect(t.Context())
	assert.Equal(t, "staging", attrs["ec2.tag.Environment"])

	// Tags readable again and the tag is really gone: it is dropped.
	d.ec2TagsAvailable = func(context.Context) error { return nil }
	attrs, problems = d.detect(t.Context())
	require.NoError(t, problems.warn)
	assert.Equal(t, map[string]string{"cloud.region": "eu-west-1"}, attrs)
}

func TestNewCloudMetadataDetector(t *testing.T) {
	d, err := newCloudMetadataDetector(&CloudMetadata{
		Detectors: []string{"ec2", "ecs", "azure", "gcp"},
		EC2:       TagsMetadata{Tags: []string{"^Name$"}},
		Azure:     TagsMetadata{Tags: []string{"^Environment$"}},
	})
	require.NoError(t, err)
	names := make([]string, 0, len(d.detectors))
	for _, nd := range d.detectors {
		names = append(names, nd.name)
	}
	assert.Equal(t, []string{"ec2", "ecs", "azure", "gcp"}, names)
	assert.Equal(t, defaultCloudMetadataRefreshInterval, d.refreshInterval)
	assert.Equal(t, cloudMetadataDetectorTimeout, d.detectorTimeout)
	assert.NotNil(t, d.ec2TagsAvailable, "tag availability is checked when EC2 tags are configured")

	d, err = newCloudMetadataDetector(&CloudMetadata{Detectors: []string{"ec2"}})
	require.NoError(t, err)
	assert.Nil(t, d.ec2TagsAvailable, "no tag check without EC2 tags")
}

func newTestAgent(t *testing.T, cfgFn func(*Config), resourceAttrs map[string]string) (*opampAgent, *stubOpAMPClient) {
	t.Helper()
	cfg := createDefaultConfig().(*Config)
	if cfgFn != nil {
		cfgFn(cfg)
	}
	set := extensiontest.NewNopSettings(extensiontest.NopType)
	for k, v := range resourceAttrs {
		set.Resource.Attributes().PutStr(k, v)
	}
	o, err := newOpampAgent(cfg, set)
	require.NoError(t, err)
	stub := &stubOpAMPClient{}
	t.Cleanup(func() {
		assert.NoError(t, o.Shutdown(t.Context()))
		stub.mu.Lock()
		defer stub.mu.Unlock()
		assert.False(t, stub.afterStop, "no agent description is sent after the OpAMP client is stopped")
	})
	o.opampClient = stub
	return o, stub
}

func nonIdentifying(d *protobufs.AgentDescription) map[string]string {
	got := map[string]string{}
	for _, kv := range d.NonIdentifyingAttributes {
		got[kv.Key] = kv.Value.GetStringValue()
	}
	return got
}

func TestCloudMetadataRefreshCycle(t *testing.T) {
	ec2 := &fakeDetector{attrs: map[string]string{"ec2.tag.Environment": "staging"}}
	o, stub := newTestAgent(t, nil, nil)
	o.cloudMetadata = newTestDetector(namedDetector{"ec2", ec2})

	attrs, changed := o.detectCloudMetadata(t.Context())
	require.True(t, changed)
	require.NoError(t, o.setCloudAttributes(attrs))
	assert.Equal(t, "staging", nonIdentifying(stub.lastDescription())["ec2.tag.Environment"])

	// Same attributes again: nothing to send.
	_, changed = o.detectCloudMetadata(t.Context())
	assert.False(t, changed)

	// Tag edited after install: picked up without a restart.
	ec2.attrs["ec2.tag.Environment"] = "prod"
	attrs, changed = o.detectCloudMetadata(t.Context())
	require.True(t, changed)
	require.NoError(t, o.setCloudAttributes(attrs))
	assert.Equal(t, "prod", nonIdentifying(stub.lastDescription())["ec2.tag.Environment"])
}

func TestSetCloudAttributesRetriesAfterFailedSend(t *testing.T) {
	ec2 := &fakeDetector{attrs: map[string]string{"ec2.tag.Environment": "staging"}}
	o, stub := newTestAgent(t, nil, nil)
	o.cloudMetadata = newTestDetector(namedDetector{"ec2", ec2})

	stub.err = errors.New("send failed")
	attrs, changed := o.detectCloudMetadata(t.Context())
	require.True(t, changed)
	require.Error(t, o.setCloudAttributes(attrs))
	assert.Empty(t, o.cloudAttrs, "attributes are not kept when they couldn't be sent")

	// The next refresh still sees a change and sends it.
	stub.err = nil
	attrs, changed = o.detectCloudMetadata(t.Context())
	require.True(t, changed)
	require.NoError(t, o.setCloudAttributes(attrs))
	assert.Equal(t, "staging", nonIdentifying(stub.lastDescription())["ec2.tag.Environment"])
}

func TestCreateAgentDescriptionCloudMetadataPrecedence(t *testing.T) {
	hostname, err := os.Hostname()
	require.NoError(t, err)

	o, _ := newTestAgent(t, func(cfg *Config) {
		cfg.AgentDescription.IncludeResourceAttributes = true
		cfg.AgentDescription.NonIdentifyingAttributes = map[string]string{"ec2.tag.Team": "configured"}
	}, map[string]string{
		// An older copy of a discovered attribute, as the Supervisor puts it in the Collector's resource.
		"ec2.tag.Environment": "stale",
	})
	o.cloudAttrs = map[string]string{
		"ec2.tag.Environment": "fresh",
		"ec2.tag.Team":        "discovered",
		"host.name":           "ip-10-0-0-1.ec2.internal",
		"os.type":             "Linux",
		"cloud.region":        "eu-west-1",
	}

	require.NoError(t, o.createAgentDescription())
	got := nonIdentifying(o.agentDescription)
	assert.Equal(t, "fresh", got["ec2.tag.Environment"], "discovered attributes win over a stale resource copy")
	assert.Equal(t, "configured", got["ec2.tag.Team"], "explicitly configured attributes win over discovered ones")
	assert.Equal(t, hostname, got["host.name"], "built-in attributes are not replaced")
	assert.Equal(t, runtime.GOOS, got["os.type"], "built-in attributes are not replaced")
	assert.Equal(t, "eu-west-1", got["cloud.region"])
}

func TestCloudMetadataTagsFromResourceAttributes(t *testing.T) {
	newAgent := func(t *testing.T, ec2 resource.Detector, tagsErr error) *opampAgent {
		o, _ := newTestAgent(t, func(cfg *Config) {
			cfg.AgentDescription.IncludeResourceAttributes = true
			cfg.AgentDescription.CloudMetadata = &CloudMetadata{
				Detectors: []string{"ec2"},
				EC2:       TagsMetadata{Tags: []string{"^Environment$"}},
			}
		}, map[string]string{
			// Copies the Supervisor made of previously reported attributes.
			"ec2.tag.Environment": "staging",
			"ec2.tag.Deselected":  "x",
			"custom":              "kept",
		})
		o.cloudMetadata.detectors = []namedDetector{{"ec2", ec2}}
		o.cloudMetadata.ec2TagsAvailable = func(context.Context) error { return tagsErr }
		return o
	}
	report := func(t *testing.T, o *opampAgent) map[string]string {
		attrs, _ := o.detectCloudMetadata(t.Context())
		require.NoError(t, o.setCloudAttributes(attrs))
		got := nonIdentifying(o.agentDescription)
		assert.Equal(t, "kept", got["custom"])
		assert.NotContains(t, got, "ec2.tag.Deselected")
		return got
	}
	noTags := map[string]string{"cloud.region": "eu-west-1"}

	t.Run("removed tag is dropped", func(t *testing.T) {
		assert.NotContains(t, report(t, newAgent(t, &fakeDetector{attrs: noTags}, nil)), "ec2.tag.Environment")
	})
	t.Run("kept while tag access is off", func(t *testing.T) {
		got := report(t, newAgent(t, &fakeDetector{attrs: noTags}, errors.New("404 not found")))
		assert.Equal(t, "staging", got["ec2.tag.Environment"])
	})
	t.Run("kept during an outage, dropped after it", func(t *testing.T) {
		ec2 := &fakeDetector{}
		o := newAgent(t, ec2, nil)
		assert.Equal(t, "staging", report(t, o)["ec2.tag.Environment"])
		assert.False(t, o.cloudMetadata.detected, "seeded tags don't count as detected")
		ec2.set(noTags, nil)
		assert.NotContains(t, report(t, o), "ec2.tag.Environment")
	})
}

func TestCloudMetadataRetriesSoonerUntilDetected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ec2 := &fakeDetector{}
		o, stub := newTestAgent(t, nil, nil)
		o.cloudMetadata = newTestDetector(namedDetector{"ec2", ec2})
		o.cloudMetadata.refreshInterval = 5 * time.Minute

		ctx, cancel := context.WithCancel(t.Context())
		o.cloudMetadataWg.Add(1)
		go o.runCloudMetadataRefresh(ctx)

		// First retry after 10s finds nothing, the second one 20s later does.
		time.Sleep(11 * time.Second)
		synctest.Wait()
		assert.Nil(t, stub.lastDescription())
		ec2.set(map[string]string{"cloud.region": "eu-west-1"}, nil)
		time.Sleep(20 * time.Second)
		synctest.Wait()
		require.NotNil(t, stub.lastDescription())
		assert.Equal(t, "eu-west-1", nonIdentifying(stub.lastDescription())["cloud.region"])

		// From then on, the refresh interval applies.
		ec2.set(map[string]string{"cloud.region": "eu-west-2"}, nil)
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		assert.Equal(t, "eu-west-1", nonIdentifying(stub.lastDescription())["cloud.region"])
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, "eu-west-2", nonIdentifying(stub.lastDescription())["cloud.region"])

		cancel()
		o.cloudMetadataWg.Wait()
	})
}

func TestCloudMetadataValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *CloudMetadata
		wantErr string
	}{
		{name: "unset", cfg: nil},
		{name: "valid", cfg: &CloudMetadata{Detectors: []string{"ec2", "azure"}, EC2: TagsMetadata{Tags: []string{"^Name$"}}}},
		{name: "no detectors", cfg: &CloudMetadata{}, wantErr: "at least one detector"},
		{name: "unknown detector", cfg: &CloudMetadata{Detectors: []string{"eks"}}, wantErr: `unsupported detector "eks"`},
		{name: "bad ec2 regex", cfg: &CloudMetadata{Detectors: []string{"ec2"}, EC2: TagsMetadata{Tags: []string{"("}}}, wantErr: "cloud_metadata::ec2::tags"},
		{name: "bad azure regex", cfg: &CloudMetadata{Detectors: []string{"azure"}, Azure: TagsMetadata{Tags: []string{"("}}}, wantErr: "cloud_metadata::azure::tags"},
		{name: "negative interval", cfg: &CloudMetadata{Detectors: []string{"ec2"}, RefreshInterval: -1}, wantErr: "must not be negative"},
		{name: "interval too short", cfg: &CloudMetadata{Detectors: []string{"ec2"}, RefreshInterval: time.Second}, wantErr: "must be at least 30s"},
		{name: "duplicate detector", cfg: &CloudMetadata{Detectors: []string{"ec2", "ec2"}}, wantErr: `detector "ec2" is listed more than once`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCloudMetadataValidatedFromTopLevelConfig(t *testing.T) {
	cfg := createDefaultConfig().(*Config)
	cfg.AgentDescription.CloudMetadata = &CloudMetadata{Detectors: []string{"eks"}}
	assert.ErrorContains(t, confmap.Validate(cfg), `unsupported detector "eks"`)
}

func TestNewOpampAgentWithoutCloudMetadata(t *testing.T) {
	o, _ := newTestAgent(t, nil, nil)
	assert.Nil(t, o.cloudMetadata, "nothing is detected when cloud_metadata is unset")
	require.NoError(t, o.createAgentDescription())
	for _, kv := range o.agentDescription.NonIdentifyingAttributes {
		assert.NotContains(t, kv.Key, "cloud.")
		assert.NotContains(t, kv.Key, ".tag.")
	}
}

func TestStartWithCloudMetadata(t *testing.T) {
	ec2 := &fakeDetector{attrs: map[string]string{"cloud.region": "eu-west-1", "ec2.tag.Environment": "staging"}}
	o, stub := newTestAgent(t, nil, nil)
	o.cloudMetadata = newTestDetector(namedDetector{"ec2", ec2})
	o.cloudMetadata.refreshInterval = 10 * time.Millisecond

	require.NoError(t, o.Start(t.Context(), componenttest.NewNopHost()))
	got := nonIdentifying(stub.lastDescription())
	assert.Equal(t, "staging", got["ec2.tag.Environment"], "the first description already has the cloud metadata")
	assert.Equal(t, "eu-west-1", got["cloud.region"])

	// The refresh loop picks up a changed tag.
	ec2.set(map[string]string{"cloud.region": "eu-west-1", "ec2.tag.Environment": "prod"}, nil)
	assert.Eventually(t, func() bool {
		return nonIdentifying(stub.lastDescription())["ec2.tag.Environment"] == "prod"
	}, 5*time.Second, 10*time.Millisecond)
	// On cleanup, Shutdown must wait for the refresh loop: newTestAgent checks
	// nothing reaches the client after Stop, and goleak checks the loop is gone.
}

func TestStartWithFailingCloudMetadataStillStarts(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	o, stub := newTestAgent(t, nil, nil)
	o.cloudMetadata = newTestDetector(
		namedDetector{"ec2", &fakeDetector{err: errors.New("imds unavailable")}},
		namedDetector{"azure", ignoringDetector{release: release}},
	)
	o.cloudMetadata.detectorTimeout = 50 * time.Millisecond
	o.cloudMetadata.waitGrace = 50 * time.Millisecond

	start := time.Now()
	require.NoError(t, o.Start(t.Context(), componenttest.NewNopHost()), "failed detection doesn't fail startup")
	assert.Less(t, time.Since(start), time.Second, "startup delay is bounded")
	assert.NotNil(t, stub.lastDescription(), "the description is still sent")
}
