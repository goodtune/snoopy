package main

import (
	"log"
	"sync"
)

// mdnsRecord is a published set of services (AvahiService).
type mdnsRecord interface {
	// Update replaces the published services.
	Update([]mdnsService) error
	GetServiceName() string
	Close() error
}

// advertiser keeps the mDNS advertisement in line with what is running. The
// RTSP stream can start long after everything else (see rtspStarter); what to
// announce in either state is up to services (advertisedServices).
type advertiser struct {
	services func(rtspRunning bool) []mdnsService
	publish  func([]mdnsService) (mdnsRecord, error)
	// named receives the service name, which Avahi may have changed.
	named func(string)

	mu      sync.Mutex
	started bool
	closed  bool
	rtsp    bool
	record  mdnsRecord
}

func publishAvahi(services []mdnsService) (mdnsRecord, error) {
	as, err := newAvahiService(services)
	if err != nil {
		return nil, err
	}
	return as, nil
}

// Start publishes the services running now.
func (a *advertiser) Start() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.started = true
	a.refresh()
}

// RTSPStarted adds the RTSP stream to the advertisement, at once or, before
// Start, when that is called.
func (a *advertiser) RTSPStarted() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rtsp = true
	if a.started && !a.closed {
		a.refresh()
	}
}

func (a *advertiser) refresh() {
	services := a.services(a.rtsp)
	if len(services) == 0 {
		log.Printf("mDNS advertisement skipped: nothing reachable from the LAN")
		return
	}
	if a.record != nil {
		if err := a.record.Update(services); err != nil {
			log.Printf("Warning: Failed to update the mDNS advertisement: %v", err)
		}
		a.named(a.record.GetServiceName())
		return
	}
	record, err := a.publish(services)
	if err != nil {
		log.Printf("Warning: Failed to start Avahi service: %v", err)
		log.Printf("Service will not be advertised via mDNS/Bonjour")
		return
	}
	a.record = record
	a.named(record.GetServiceName())
	log.Printf("Avahi service started successfully")
}

// Close withdraws the advertisement.
func (a *advertiser) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	if a.record != nil {
		_ = a.record.Close()
		a.record = nil
	}
}
