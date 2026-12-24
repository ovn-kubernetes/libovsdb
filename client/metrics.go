package client

import (
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

const libovsdbName = "libovsdb"

type metrics struct {
	numUpdates      *prometheus.CounterVec
	numTableUpdates *prometheus.CounterVec
	numDisconnects  prometheus.Counter
	numMonitors     prometheus.Gauge

	inboundOverflows       prometheus.Counter
	inboundBacklogMessages prometheus.GaugeFunc
	inboundBacklogBytes    prometheus.GaugeFunc
	inbound                atomic.Pointer[inboundQueue]
	registerOnce           sync.Once
}

func (m *metrics) init(modelName string, namespace, subsystem string) {
	// labels that are the same across all metrics
	constLabels := prometheus.Labels{"primary_model": modelName}

	if namespace == "" {
		namespace = libovsdbName
		subsystem = ""
	}

	m.numUpdates = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace:   namespace,
			Subsystem:   subsystem,
			Name:        "update_messages_total",
			Help:        "Count of libovsdb monitor update messages processed, partitioned by database",
			ConstLabels: constLabels,
		},
		[]string{"database"},
	)

	m.numTableUpdates = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace:   namespace,
			Subsystem:   subsystem,
			Name:        "table_updates_total",
			Help:        "Count of libovsdb monitor update messages per table",
			ConstLabels: constLabels,
		},
		[]string{"database", "table"},
	)

	m.numDisconnects = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace:   namespace,
			Subsystem:   subsystem,
			Name:        "disconnects_total",
			Help:        "Count of libovsdb disconnects encountered",
			ConstLabels: constLabels,
		},
	)

	m.numMonitors = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Namespace:   namespace,
			Subsystem:   subsystem,
			Name:        "monitors",
			Help:        "Number of running libovsdb ovsdb monitors",
			ConstLabels: constLabels,
		},
	)

	m.inboundOverflows = prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace:   namespace,
			Subsystem:   subsystem,
			Name:        "inbound_overflows_total",
			Help:        "Count of connections closed because the inbound update backlog reached its limit",
			ConstLabels: constLabels,
		},
	)

	m.inboundBacklogMessages = prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Namespace:   namespace,
			Subsystem:   subsystem,
			Name:        "inbound_backlog_messages",
			Help:        "Number of server notifications waiting to be applied to the cache",
			ConstLabels: constLabels,
		},
		func() float64 { events, _ := m.inboundStats(); return float64(events) },
	)

	m.inboundBacklogBytes = prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Namespace:   namespace,
			Subsystem:   subsystem,
			Name:        "inbound_backlog_bytes",
			Help:        "Approximate bytes of server notifications waiting to be applied to the cache",
			ConstLabels: constLabels,
		},
		func() float64 { _, bytes := m.inboundStats(); return float64(bytes) },
	)
}

func (m *metrics) inboundStats() (events, bytes int) {
	if q := m.inbound.Load(); q != nil {
		return q.stats()
	}
	return 0, 0
}

func (m *metrics) register(r prometheus.Registerer) {
	m.registerOnce.Do(func() {
		r.MustRegister(
			m.numUpdates,
			m.numTableUpdates,
			m.numDisconnects,
			m.numMonitors,
			m.inboundOverflows,
			m.inboundBacklogMessages,
			m.inboundBacklogBytes,
		)
	})
}

func (o *ovsdbClient) registerMetrics() {
	if !o.options.shouldRegisterMetrics || o.options.registry == nil {
		return
	}
	o.metrics.register(o.options.registry)
	o.options.shouldRegisterMetrics = false
}
