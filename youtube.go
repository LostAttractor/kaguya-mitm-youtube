// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"cmp"
	"context"
	"errors"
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

type statusReport struct {
	CachedKeys int `json:"cached_keys"`
}

type protocolObservation struct {
	stages *prometheus.HistogramVec
	logger *logrus.Entry
}

func (o *protocolObservation) stageWith(logger *logrus.Entry, name string, started time.Time) {
	if o == nil {
		return
	}
	elapsed := time.Since(started)
	if o.stages != nil {
		o.stages.WithLabelValues(name).Observe(elapsed.Seconds())
	}
	if logger = cmp.Or(logger, o.logger); logger != nil && logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		logger.WithFields(logrus.Fields{"stage": name, "duration": elapsed}).Debug("YouTube protocol stage complete")
	}
}

func (o *protocolObservation) eventWith(logger *logrus.Entry, name string) {
	if o == nil {
		return
	}
	if logger = cmp.Or(logger, o.logger); logger != nil && logger.Logger.IsLevelEnabled(logrus.DebugLevel) {
		logger.WithField("event", name).Debug("YouTube protocol event")
	}
}

func Configure(spec plugin.Spec) (plugin.Configured, error) {
	if err := plugin.DecodeEmptySettings(spec.Config); err != nil {
		return plugin.Configured{}, err
	}
	return plugin.Static(plugin.StaticOptions{
		Plan: plan(),
		Build: func(ctx context.Context, services plugin.RuntimeServices) (*plugin.Instance, error) {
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
			outcomes := cmp.Or(services.Outcomes, plugin.NewOutcomeRecorder())
			stages := prometheus.NewHistogramVec(prometheus.HistogramOpts{
				Name: "protocol_stage_duration_seconds",
				Help: "YouTube protocol stage wall-clock duration, excluding host snapshot and transport time.",
			}, []string{"stage"})
			p := &youtube{
				budget:      services.BodyMemory,
				keys:        keys,
				release:     release,
				observation: protocolObservation{stages: stages, logger: services.Logger},
				stats:       diagnostics{outcomes: outcomes},
			}
			return &plugin.Instance{
				HTTP:    p.handle,
				Report:  func() any { return statusReport{CachedKeys: p.keys.cachedKeys()} },
				Health:  func() plugin.HealthStatus { return plugin.Healthy() },
				Metrics: stages,
				Close:   p.Close,
				State:   p,
			}, nil
		},
	}), nil
}

func plan() plugin.Plan {
	var scope plugin.Scope
	for _, host := range []string{"youtubei.googleapis.com", "youtubei-att.googleapis.com", "*.googlevideo.com"} {
		scope = append(scope, plugin.HostRule{Host: host, Ports: []uint16{443}})
	}
	return plugin.Plan{HTTP: []plugin.HTTPScope{{Scope: scope, PreserveRoute: true}}}
}

func (p *youtube) Close() error {
	if p.release == nil {
		return nil
	}
	return p.release()
}
