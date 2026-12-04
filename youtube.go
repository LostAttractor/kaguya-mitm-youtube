// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
)

var Plugin = plugin.Definition{
	Configure: Configure,
	Commands:  Commands,
}

type youtube struct {
	budget      *membuffer.Budget
	keys        *keyState
	release     func() error
	observation protocolObservation
	stats       diagnostics
}

type protocolObservation struct {
	stages *prometheus.HistogramVec
	logger *logrus.Entry
}

func (o *protocolObservation) stage(name string, started time.Time) {
	if o == nil {
		return
	}
	elapsed := time.Since(started)
	if o.stages != nil {
		o.stages.WithLabelValues(name).Observe(elapsed.Seconds())
	}
	if o.logger != nil && o.logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		o.logger.WithFields(logrus.Fields{"stage": name, "duration": elapsed}).Debug("YouTube protocol stage complete")
	}
}

func (o *protocolObservation) event(name string) {
	if o != nil && o.logger != nil && o.logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		o.logger.WithField("event", name).Debug("YouTube protocol event")
	}
}

func Configure(spec plugin.Spec) (plugin.Configured, error) {
	if err := plugin.DecodeEmptySettings(spec.Config); err != nil {
		return plugin.Configured{}, err
	}
	return plugin.Configured{
		Plan: plan(),
		Build: func(ctx context.Context, services plugin.RuntimeServices) (plugin.Plugin, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if services.BodyMemory == nil {
				return nil, errors.New("youtube requires body memory budget")
			}
			keys, release, err := plugin.AcquireSharedState(ctx, services.SharedStates, "youtube-keys-v1", func() (*keyState, error) {
				return newKeyState(), nil
			})
			if err != nil {
				return nil, err
			}
			p := &youtube{budget: services.BodyMemory, keys: keys, release: release}
			p.observation.logger = services.Logger
			if services.Metrics != nil {
				p.observation.stages = prometheus.NewHistogramVec(prometheus.HistogramOpts{
					Name: "protocol_stage_duration_seconds",
					Help: "YouTube protocol stage wall-clock duration, excluding host snapshot and transport time.",
				}, []string{"stage"})
				if err := services.Metrics.Register(p); err != nil {
					_ = p.Close()
					return nil, err
				}
			}
			return p, nil
		},
	}, nil
}

func plan() plugin.Plan {
	var scope plugin.Scope
	for _, host := range []string{"youtubei.googleapis.com", "youtubei-att.googleapis.com", "*.googlevideo.com"} {
		scope = append(scope, plugin.HostRule{Host: host, Ports: []uint16{443}})
	}
	return plugin.Plan{HTTP: []plugin.HTTPScope{{Scope: scope, PreserveRoute: true}}}
}

func (p *youtube) Close() error { return p.release() }

var _ plugin.HTTPPlugin = (*youtube)(nil)
var _ plugin.Reporter = (*youtube)(nil)
var _ prometheus.Collector = (*youtube)(nil)
var _ io.Closer = (*youtube)(nil)
