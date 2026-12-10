/*
 * SPDX-License-Identifier: Apache-2.0
 * Copyright 2026 Hygon Information Technology Co., Ltd.
 */

package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/HYGON-AI/hcu-dcgm/v3/pkg/dcgm"
	"github.com/HYGON-AI/k8s-hcu-label-node/internal/pkg/labelnode"
	"github.com/golang/glog"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/watch"
)

const defaultLabelPrefix = "hygon.com/hcu"

// labelPrefix is the node label key prefix, overridable via LABEL_PREFIX.
var labelPrefix = defaultLabelPrefix

// initLabelPrefix reads LABEL_PREFIX and checks that every label key derived from it is valid.
func initLabelPrefix() error {
	prefix := strings.TrimSpace(os.Getenv("LABEL_PREFIX"))
	if prefix == "" {
		return nil
	}
	for _, key := range []string{prefix, prefix + ".name", prefix + ".cu-count", prefix + ".vram", prefix + ".driver-version"} {
		if errs := validation.IsQualifiedName(key); len(errs) > 0 {
			return fmt.Errorf("invalid LABEL_PREFIX %q: label key %q: %s", prefix, key, strings.Join(errs, "; "))
		}
	}
	labelPrefix = prefix
	return nil
}

func idleForever() {
	select {}
}

const (
	// Driver wait backoff: poll every 10s for the first 2 minutes, every
	// minute until 10 minutes, then every 5 minutes. A driver that shows up
	// late must still be picked up, while one that never shows up must not
	// keep the node busy polling forever.
	driverWaitFastInterval = 10 * time.Second
	driverWaitSlowInterval = time.Minute
	driverWaitMaxInterval  = 5 * time.Minute
	driverWaitFastPeriod   = 2 * time.Minute
	driverWaitSlowPeriod   = 10 * time.Minute
	// driverWaitHeartbeat bounds the silence while waiting, so a node stuck
	// without a driver is still visible in the logs.
	driverWaitHeartbeat = 30 * time.Minute

	// dcgmRetryInterval is the delay between failed DCGM init attempts. Init
	// already retries internally for up to a couple of minutes while device
	// enumeration settles, so the outer loop can be slow.
	dcgmRetryInterval = 30 * time.Second

	// driverCheckInterval is how often the running component re-checks the
	// driver, so a driver reload is noticed and the labels are refreshed.
	driverCheckInterval = 30 * time.Second
)

// driverTransition reports what a driver probe changed.
type driverTransition int

const (
	driverUnchanged driverTransition = iota
	driverLost
	driverRecovered
)

// driverMonitor remembers whether the driver was usable at the last probe.
type driverMonitor struct {
	ready bool
}

// observe records one probe result and reports whether the driver just went
// away or just came back.
func (m *driverMonitor) observe(up bool) driverTransition {
	switch {
	case up && !m.ready:
		m.ready = true
		return driverRecovered
	case !up && m.ready:
		m.ready = false
		return driverLost
	default:
		return driverUnchanged
	}
}

// driverWaitPlan returns the delay before the next driver check and the backoff
// level, so callers can log only when the level changes.
func driverWaitPlan(elapsed time.Duration) (time.Duration, int) {
	switch {
	case elapsed < driverWaitFastPeriod:
		return driverWaitFastInterval, 0
	case elapsed < driverWaitSlowPeriod:
		return driverWaitSlowInterval, 1
	default:
		return driverWaitMaxInterval, 2
	}
}

// waitForDriver blocks until check reports the HCU driver is usable, backing off
// as the wait gets longer. It returns immediately when the driver is already
// loaded, and never gives up: the driver may be installed long after the pod
// starts.
func waitForDriver(check func() bool, sleep func(time.Duration), now func() time.Time) {
	start := now()
	lastLevel := -1
	var lastLog time.Time

	for !check() {
		elapsed := now().Sub(start)
		interval, level := driverWaitPlan(elapsed)
		if level != lastLevel || now().Sub(lastLog) >= driverWaitHeartbeat {
			glog.Infof("HCU driver not ready yet, still waiting (elapsed %s, checking every %s)",
				elapsed.Round(time.Second), interval)
			lastLevel = level
			lastLog = now()
		}
		sleep(interval)
	}

	if lastLog.IsZero() {
		glog.Infoln("HCU driver loaded")
	} else {
		glog.Infof("HCU driver loaded after %s, continuing initialization",
			now().Sub(start).Round(time.Second))
	}
}

// initDCGM calls init until it succeeds. A failed attempt can leave partial
// state behind, so shutdown runs between attempts.
func initDCGM(init func() error, shutdown func() error, sleep func(time.Duration)) {
	for attempt := 1; ; attempt++ {
		err := init()
		if err == nil {
			if attempt > 1 {
				glog.Infof("DCGM initialized after %d attempts", attempt)
			}
			return
		}
		glog.Errorf("DCGM init error (attempt %d): %v, retrying in %s", attempt, err, dcgmRetryInterval)
		_ = shutdown()
		sleep(dcgmRetryInterval)
	}
}

func checkHCUStatus() bool {
	cmd := exec.Command("bash", "-c", "lspci | grep Display | grep Chengdu || lspci | grep Co-processor | grep Chengdu")
	output, err := cmd.Output()
	return !(err != nil || len(strings.TrimSpace(string(output))) == 0)
}

func checkHCUDriver() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "/opt/hyhal/bin/hy-smi")

	return cmd.Run() == nil
}

// GetHCUDriverVersion returns the HCU driver version, or an empty string on failure.
func GetHCUDriverVersion() string {
	cmd := exec.Command("/opt/hyhal/bin/hy-smi", "--showdriverversion")

	output, err := cmd.Output()
	if err != nil {
		return ""
	}

	// Match "Driver Version: xxx"
	re := regexp.MustCompile(`Driver Version:\s*([^\s]+)`)

	match := re.FindSubmatch(output)
	if len(match) != 2 {
		return ""
	}

	return string(bytes.TrimSpace(match[1]))
}

func updateLabels(nodeName string, name, cuCount, vram, driverVersion bool) map[string]string {
	labels := map[string]string{labelPrefix: "true"}

	// Keep the base label even when device info fails, otherwise downstream components treat the node as having no HCU
	device, err := dcgm.GetDeviceInfo(0)
	if err != nil {
		glog.Errorf("GetDeviceInfo error: %v", err)
	} else {
		if name {
			labels[labelPrefix+".name"] = device.Name
		}
		if cuCount {
			labels[labelPrefix+".cu-count"] = strconv.Itoa(device.ComputeUnitCount)
		}
		if vram {
			labels[labelPrefix+".vram"] = strconv.Itoa(int(math.Ceil(float64(device.GlobalMemSize)/math.Pow(1024, 3)))) + "G"
		}
	}

	// The driver version comes from hy-smi and does not depend on DCGM
	if driverVersion {
		if version := GetHCUDriverVersion(); version != "" {
			labels[labelPrefix+".driver-version"] = version
		} else {
			glog.Warning("Get HCU driver version failed, skip driver-version label")
		}
	}

	if err := labelnode.LabelNode(nodeName, labels); err != nil {
		glog.Errorf("Label node error: %v", err)
	}

	return labels
}

func main() {
	var name = flag.Bool("name", false, "HCU name label is required")
	var cuCount = flag.Bool("cu-count", false, "HCU CU number label is required")
	var vram = flag.Bool("vram", false, "HCU vram label is required")
	var driverVersion = flag.Bool("driver-version", false, "HCU driver version label is required")
	flag.Parse()
	defer glog.Flush()

	if err := initLabelPrefix(); err != nil {
		glog.Exitln(err)
	}
	glog.Infoln("Label prefix: ", labelPrefix)

	if !checkHCUStatus() {
		glog.Infoln("HCU not exists in this node, idle")
		idleForever()
	}

	glog.Infoln("HCU exists in this node")

	nodeName := os.Getenv("NODE_NAME")
	if nodeName == "" {
		glog.Exitln("NODE_NAME is empty, inject it via Downward API (spec.nodeName)")
	}
	glog.Infoln("Get NodeName : ", nodeName)

	if err := labelnode.LabelNode(nodeName, map[string]string{labelPrefix: "true"}); err != nil {
		glog.Errorf("Label node error: %v", err)
	}

	// The driver can show up after this pod starts (a separate installer, or a
	// slow module load), so wait for it instead of going idle forever.
	waitForDriver(checkHCUDriver, time.Sleep, time.Now)

	// dcgm.Init also fails while the driver is still settling; keep retrying.
	initDCGM(dcgm.Init, dcgm.ShutDown, time.Sleep)
	defer dcgm.ShutDown()

	expectedLabels := updateLabels(nodeName, *name, *cuCount, *vram, *driverVersion)

	client, err := labelnode.NewClient()
	if err != nil {
		glog.Fatalf("Create clientset error: %v", err)
	}

	// The driver is usable at this point; the monitor notices if it goes away
	// at runtime and brings DCGM and the labels back when it returns.
	monitor := &driverMonitor{ready: true}
	ticker := time.NewTicker(driverCheckInterval)
	defer ticker.Stop()

	// A watch ends on timeout or API server restart, so it must be re-established to keep guarding the labels
	for {
		watcher, err := client.CoreV1().Nodes().Watch(
			context.TODO(),
			metav1.ListOptions{
				FieldSelector: fields.OneTermEqualSelector("metadata.name", nodeName).String(),
			},
		)
		if err != nil {
			glog.Errorf("Create watcher error: %v, retrying...", err)
			time.Sleep(5 * time.Second)
			continue
		}

		expectedLabels = watchNode(watcher, nodeName, expectedLabels, *name, *cuCount, *vram, *driverVersion, monitor, ticker.C)
		// Avoid busy looping when the watch closes immediately
		time.Sleep(time.Second)
	}
}

// watchNode consumes watch events until the channel closes and returns the
// latest expected labels. A periodic probe notices a driver reload that
// happens at runtime and re-initializes DCGM before refreshing the labels.
func watchNode(watcher watch.Interface, nodeName string, expectedLabels map[string]string,
	name, cuCount, vram, driverVersion bool, monitor *driverMonitor, ticks <-chan time.Time) map[string]string {
	defer watcher.Stop()

	events := watcher.ResultChan()
	for {
		select {
		case event, ok := <-events:
			if !ok {
				glog.Infoln("Watch channel closed, re-establishing...")
				return expectedLabels
			}
			if event.Type != watch.Modified {
				continue
			}

			node, ok := event.Object.(*v1.Node)
			if !ok {
				glog.Warningf("Unexpected watch object type %T", event.Object)
				continue
			}

			for k, v := range expectedLabels {
				if node.Labels[k] != v {
					glog.Infof("Label %s changed (expected=%s, got=%s), resetting...", k, v, node.Labels[k])
					expectedLabels = updateLabels(nodeName, name, cuCount, vram, driverVersion)
					break
				}
			}
		case <-ticks:
			switch monitor.observe(checkHCUDriver()) {
			case driverLost:
				// Keep the labels: device-plugin schedules through the base
				// label, so removing it could stop device-plugin on this node
				// and leave the driver with nothing to register into.
				glog.Warningln("HCU driver lost, keeping labels until it comes back")
			case driverRecovered:
				glog.Infoln("HCU driver is back, re-initializing DCGM and refreshing labels")
				_ = dcgm.ShutDown()
				initDCGM(dcgm.Init, dcgm.ShutDown, time.Sleep)
				expectedLabels = updateLabels(nodeName, name, cuCount, vram, driverVersion)
			}
		}
	}
}
