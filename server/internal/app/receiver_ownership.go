package app

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Session reservations outlive cancellation. Only the worker which has closed
// its stream/child process releases its generation of the reservation.
type receiverReservation struct {
	owner      string
	generation uint64
}
type receiverOwnership struct {
	mu   sync.Mutex
	next uint64
	held map[string]receiverReservation
}

func receiverExclusionReason(d SDRDevice) string {
	identity := strings.ToLower(strings.TrimSpace(stringValue(d.Serial)))
	if strings.HasSuffix(identity, "c5cb") || (strings.EqualFold(d.Kind, "HackRF") && strings.HasSuffix(strings.ToLower(d.ID), "c5cb")) {
		return "damaged HackRF c5cb is excluded from all receiver workflows"
	}
	return ""
}
func receiverKey(d SDRDevice) string {
	if serial := strings.TrimSpace(stringValue(d.Serial)); serial != "" {
		return strings.ToLower(d.Kind + ":" + serial)
	}
	if strings.EqualFold(d.Kind, "RTL-TCP") {
		return "rtl-tcp:" + net.JoinHostPort(strings.ToLower(strings.TrimSpace(d.Host)), strconv.Itoa(d.Port))
	}
	return strings.ToLower(strings.TrimSpace(d.ID))
}
func receiverUsable(d SDRDevice) error {
	if reason := receiverExclusionReason(d); reason != "" {
		return errors.New(reason)
	}
	if d.ID == "" || !d.Connected || !d.Available {
		return fmt.Errorf("%s is not connected and available", firstNonEmpty(d.Name, d.ID, "receiver"))
	}
	return nil
}
func (b *receiverOwnership) checkLocked(devices []SDRDevice, ignore string) error {
	seen := map[string]bool{}
	for _, d := range devices {
		if err := receiverUsable(d); err != nil {
			return err
		}
		key := receiverKey(d)
		if seen[key] {
			return fmt.Errorf("%s is selected more than once through the same physical receiver", d.Name)
		}
		seen[key] = true
		if h, ok := b.held[key]; ok && h.owner != ignore {
			return fmt.Errorf("%s is reserved by %s; wait for confirmed release", firstNonEmpty(d.Name, d.ID), h.owner)
		}
	}
	return nil
}
func (b *receiverOwnership) check(devices []SDRDevice, ignore string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.checkLocked(devices, ignore)
}
func (b *receiverOwnership) acquire(owner string, devices []SDRDevice) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.checkLocked(devices, ""); err != nil {
		return nil, err
	}
	if b.held == nil {
		b.held = map[string]receiverReservation{}
	}
	b.next++
	generation := b.next
	keys := make([]string, 0, len(devices))
	for _, d := range devices {
		key := receiverKey(d)
		keys = append(keys, key)
		b.held[key] = receiverReservation{owner, generation}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			for _, key := range keys {
				if b.held[key].generation == generation {
					delete(b.held, key)
				}
			}
		})
	}, nil
}
func (b *receiverOwnership) owner(d SDRDevice) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held[receiverKey(d)].owner
}
func (b *receiverOwnership) idle() bool { b.mu.Lock(); defer b.mu.Unlock(); return len(b.held) == 0 }
func waitReceiverDone(done <-chan struct{}) bool {
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(15 * time.Second):
		return false
	}
}

func (r *Runtime) reserveReceivers(owner string, devices []SDRDevice) (func(), error) {
	r.mu.RLock()
	closing := r.shuttingDown
	r.mu.RUnlock()
	if closing {
		return nil, errors.New("GP-SDR is shutting down")
	}
	release, err := r.receiverOwnership.acquire(owner, devices)
	if err != nil {
		return nil, err
	}
	return releaseWithRTLShutdown(devices, release), nil
}

func releaseWithRTLShutdown(devices []SDRDevice, release func()) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			for _, d := range devices {
				if d.Kind == "RTL-SDR" {
					shutdownLocalRTLDevice(d.ID)
				}
			}
			release()
		})
	}
}
