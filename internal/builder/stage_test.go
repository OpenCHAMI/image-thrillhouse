// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package builder

import (
	"context"
	"fmt"
	"testing"

	"github.com/openchami/image-thrillhouse/internal/config"
	"github.com/openchami/image-thrillhouse/internal/container"
	"github.com/openchami/image-thrillhouse/internal/publisher"
)

// failingStager fails every Publish and records Discard calls.
type failingStager struct {
	fakePublisher
	discarded []string
}

func (p *failingStager) Publish(ctx context.Context, c container.Container, name string, tags []string, labels map[string]string) error {
	p.PublishCalls++
	return fmt.Errorf("s3 unavailable")
}

func (p *failingStager) Discard(ctx context.Context, tag string) error {
	p.discarded = append(p.discarded, tag)
	return nil
}

func stageConfig() *config.Config {
	return &config.Config{
		Meta:  config.Meta{Name: "test", Tags: []string{"abc"}, From: "docker.io/library/alpine"},
		Layer: config.Layer{Manager: config.Manager{Name: "dnf"}},
	}
}

func TestBuild_StagesAfterPublish(t *testing.T) {
	pub := &fakePublisher{}
	stager := &fakePublisher{}
	b := buildableBuilder(stageConfig(), &fakeContainer{}, fakeBackendBase{}, []publisher.Publisher{pub})
	b.SetStagers([]publisher.Publisher{stager})

	if err := b.Build(context.Background()); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if pub.PublishCalls != 1 || stager.PublishCalls != 1 {
		t.Errorf("publish calls: publisher %d, stager %d; want 1, 1", pub.PublishCalls, stager.PublishCalls)
	}
}

// A failed stage must not fail the build, and must discard whatever it left so
// an older complete set under the same tag isn't promoted instead.
func TestBuild_StageFailureWarnsAndDiscards(t *testing.T) {
	stager := &failingStager{}
	b := buildableBuilder(stageConfig(), &fakeContainer{}, fakeBackendBase{}, []publisher.Publisher{&fakePublisher{}})
	b.SetStagers([]publisher.Publisher{stager})

	if err := b.Build(context.Background()); err != nil {
		t.Fatalf("Build failed on a staging error: %v", err)
	}
	if len(stager.discarded) != 1 || stager.discarded[0] != "abc" {
		t.Errorf("discarded %v, want [abc]", stager.discarded)
	}
}

// Stagers stay out of the skip-if-exists probe: an image already in the
// registry is not rebuilt just because it was never staged.
func TestBuild_SkipIfExistsIgnoresStagers(t *testing.T) {
	pub := &fakePublisher{ExistsReturn: true}
	stager := &fakePublisher{ExistsReturn: false}
	b := buildableBuilder(stageConfig(), &fakeContainer{}, fakeBackendBase{}, []publisher.Publisher{pub})
	b.SetStagers([]publisher.Publisher{stager})
	b.SetSkipIfExists(true)

	if err := b.Build(context.Background()); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if stager.ExistsCalls != 0 || stager.PublishCalls != 0 || pub.PublishCalls != 0 {
		t.Errorf("expected a skipped build; stager exists=%d publish=%d, publisher publish=%d",
			stager.ExistsCalls, stager.PublishCalls, pub.PublishCalls)
	}
}
