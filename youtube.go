// SPDX-License-Identifier: AGPL-3.0-only

package youtube

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/membuffer"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
)

var Plugin = plugin.Definition{
	Configure: Configure,
	Resources: func(context.Context, plugin.Spec, plugin.Services) (plugin.Resources, error) {
		return plugin.Resources{Plan: new(plan())}, nil
	},
	Commands: Commands,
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

func Configure(spec plugin.Spec) (plugin.Factory, error) {
	if err := plugin.DecodeSettings(spec.Config, &struct{}{}); err != nil {
		return nil, err
	}
	return func(ctx context.Context, services plugin.Services) (plugin.Plugin, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if services.BodyMemory == nil {
			return nil, errors.New("youtube requires body memory budget")
		}
		p := &youtube{budget: services.BodyMemory}
		if services.SharedStates == nil {
			p.keys = newKeyState()
			p.release = p.keys.Close
		} else {
			state, release, err := services.SharedStates.Acquire(ctx, "youtube-keys-v1", func() (io.Closer, error) { return newKeyState(), nil })
			if err != nil {
				return nil, err
			}
			var ok bool
			p.keys, ok = state.(*keyState)
			if !ok {
				_ = release()
				return nil, errors.New("incompatible youtube shared state")
			}
			p.release = release
		}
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
	}, nil
}

func (*youtube) Plan() plugin.Plan { return plan() }

func plan() plugin.Plan {
	var scope plugin.Scope
	for _, host := range []string{"youtubei.googleapis.com", "youtubei-att.googleapis.com", "*.googlevideo.com"} {
		scope = append(scope, plugin.HostRule{Host: host, Ports: []uint16{443}})
	}
	return plugin.Plan{Scopes: []plugin.HTTPScope{{Scope: scope, PreserveRoute: true}}}
}

func (p *youtube) Close() error { return p.release() }

var _ plugin.HTTPPlugin = (*youtube)(nil)
var _ plugin.Reporter = (*youtube)(nil)
var _ prometheus.Collector = (*youtube)(nil)
var _ io.Closer = (*youtube)(nil)
