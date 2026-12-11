package src

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/koron/go-ssdp"
)

// The advertiser is a singleton: Init() runs again on restore/settings
// reload and must not stack duplicate sockets, goroutines and signal
// handlers. SSDP is optional discovery sugar; its failure must never
// abort startup.
var (
	ssdpMutex      sync.Mutex
	ssdpAdvertiser *ssdp.Advertiser
	ssdpQuit       chan os.Signal
)

// SSDP : SSPD / DLNA Server
func SSDP() (err error) {

	ssdpMutex.Lock()
	defer ssdpMutex.Unlock()

	if Settings.SSDP == false || System.Flag.Info == true {
		if ssdpAdvertiser != nil {
			ssdpAdvertiser.Bye()
			ssdpAdvertiser.Close()
			ssdpAdvertiser = nil
		}
		if ssdpQuit != nil {
			signal.Stop(ssdpQuit)
			ssdpQuit = nil
		}
		return nil
	}

	if ssdpAdvertiser != nil {
		return nil
	}

	showInfo(fmt.Sprintf("SSDP / DLNA:%t", Settings.SSDP))

	// Debug SSDP
	if System.Flag.Debug == 3 {
		ssdp.Logger = log.New(os.Stderr, "[SSDP] ", log.LstdFlags)
	}

	ad, err := ssdp.Advertise(
		"upnp:rootdevice", // send as "ST"
		fmt.Sprintf("uuid:%s::upnp:rootdevice", System.DeviceID), // send as "USN"
		fmt.Sprintf("%s/device.xml", System.URLBase),             // send as "LOCATION"
		System.AppName, // send as "SERVER"
		1800)           // send as "maxAge" in "CACHE-CONTROL"

	if err != nil {
		// Non-fatal: multicast may be unavailable (container network,
		// firewall) while the DVR itself works fine without discovery.
		ShowError(fmt.Errorf("SSDP advertise failed, continuing without SSDP discovery: %w", err), 0)
		return nil
	}

	ssdpAdvertiser = ad

	quit := make(chan os.Signal, 1)
	ssdpQuit = quit
	// SIGTERM is what docker stop sends; without it Plex keeps a ghost
	// device until max-age expiry because no ssdp:byebye is sent.
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)

	go func(adv *ssdp.Advertiser) {

		ticker := time.NewTicker(300 * time.Second)
		defer ticker.Stop()

		for {

			select {

			case <-ticker.C:
				if aliveErr := adv.Alive(); aliveErr != nil {
					ShowError(aliveErr, 0)
					adv.Bye()
					adv.Close()

					ssdpMutex.Lock()
					if ssdpAdvertiser == adv {
						ssdpAdvertiser = nil
					}
					ssdpMutex.Unlock()

					return
				}

			case <-quit:
				adv.Bye()
				adv.Close()
				os.Exit(0)

			}

		}

	}(ad)

	return nil
}
