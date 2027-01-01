// Copyright 2019 The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// modified from https://github.com/prometheus/procfs/blob/master/sysfs/class_infiniband.go

// Package class adapts health-validation's sensor observations to GPUd's stored port data.
package class

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
	ibsensor "github.com/dsx-ai-factory/health-validation/collect/sensors/infiniband"
	ibsignals "github.com/dsx-ai-factory/health-validation/collect/signals/infiniband"
	ibsource "github.com/dsx-ai-factory/health-validation/collect/source/infiniband"
)

// Reader retains one sensor across checks and supplements its port inventory
// with the optional retry-exceeded counter until the sensor exposes that signal.
type Reader struct {
	sensor     collect.Sensor
	files      fs.FS
	restricted sync.Map // sysfs paths returning EINVAL on restricted functions
}

func New(rootDir string, excludedDevices ...string) *Reader {
	if rootDir == "" {
		rootDir = DefaultRootDir
	}
	return newReader(os.DirFS(rootDir), excludedDevices...)
}

func newReader(files fs.FS, excludedDevices ...string) *Reader {
	source := ibsource.New(files, ibsource.WithExcludedDevices(excludedDevices...))
	// Keep the full Linux RDMA port inventory. The component selects IB ports
	// when it evaluates health and publishes counters.
	return &Reader{
		sensor: ibsensor.New(source, ibsensor.WithLinkLayers("InfiniBand", "Ethernet", "Unknown", "Unspecified")),
		files:  files,
	}
}

// Read collects the configured port inventory through the public sensor.
func (r *Reader) Read(ctx context.Context) (Devices, error) {
	now := time.Now()
	cycle, err := collect.NewCycle("gpud.infiniband."+now.Format(time.RFC3339Nano), now)
	if err != nil {
		return nil, err
	}
	batch, err := r.sensor.Measure(ctx, collect.WithCycle(cycle))
	if err != nil {
		return nil, err
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	devices, err := devicesFromObservations(batch)
	if err != nil {
		return nil, err
	}
	for _, device := range devices {
		for i := range device.Ports {
			port := &device.Ports[i]
			name := fmt.Sprintf("%s/ports/%d/hw_counters/req_transport_retries_exceeded", device.Name, port.Port)
			port.HWCounters.ReqTransportRetriesExceeded, err = r.readRetryExceeded(name)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", name, err)
			}
		}
	}
	return devices, nil
}

func (r *Reader) readRetryExceeded(name string) (*uint64, error) {
	if _, skip := r.restricted.Load(name); skip {
		return nil, nil
	}
	// Match the sensor's optional counter policy, including skipping special files
	// and remembering EINVAL so a restricted function is only probed once.
	info, err := fs.Lstat(r.files, name)
	var raw []byte
	if err == nil {
		if !info.Mode().IsRegular() {
			return nil, nil
		}
		raw, err = fs.ReadFile(r.files, name)
	}
	switch {
	case errors.Is(err, syscall.EINVAL):
		r.restricted.Store(name, true)
		return nil, nil
	case isUnavailableCounterError(err):
		return nil, nil
	case err != nil:
		return nil, err
	}
	value := strings.TrimSpace(string(raw))
	if strings.Contains(value, "N/A (no PMA)") {
		return nil, nil
	}
	parser := newValueParser(value)
	count := parser.PUInt64()
	return count, parser.Err()
}

// devicesFromObservations is a pure conversion: missing counters remain nil,
// and required-field collection failures never become healthy zero values.
func devicesFromObservations(batch *observation.ObservationBatch) (Devices, error) {
	if batch == nil {
		return nil, fmt.Errorf("InfiniBand sensor returned no observation batch")
	}
	devices := make(Devices, 0)
	for _, reading := range batch.Observations {
		if reading == nil {
			return nil, fmt.Errorf("InfiniBand sensor returned a nil observation")
		}
		if reading.GetCollectionError() != nil {
			if err := readingError(reading); err != nil {
				return nil, err
			}
			continue
		}
		if missing := reading.GetNoValue(); missing != nil {
			if isCounter(reading.SignalId) && missing.Reason == observation.NoValueReasonNotSupported {
				continue
			}
			return nil, fmt.Errorf("InfiniBand signal %s has no value: %s", reading.SignalId, missing.Detail)
		}
		if reading.GetValue() == nil {
			return nil, fmt.Errorf("InfiniBand signal %s has no outcome", reading.SignalId)
		}
		portRef := reading.Target.GetInfiniBandPort()
		name := reading.Target.GetInfiniBandDevice().GetName()
		if portRef != nil {
			name = portRef.GetDevice().GetName()
		}
		if len(devices) == 0 || devices[len(devices)-1].Name != name {
			devices = append(devices, Device{Name: name, Ports: make([]Port, 0)})
		}
		device := &devices[len(devices)-1]
		var text *string
		switch reading.SignalId {
		case ibsignals.FirmwareVersion.ID():
			text = &device.FirmwareVersion
		case ibsignals.BoardID.ID():
			text = &device.BoardID
		case ibsignals.HCAType.ID():
			text = &device.HCAType
		default:
			if portRef == nil {
				return nil, fmt.Errorf("InfiniBand signal %s has no port target", reading.SignalId)
			}
			number := uint(portRef.GetPort())
			if len(device.Ports) == 0 || device.Ports[len(device.Ports)-1].Port != number {
				device.Ports = append(device.Ports, Port{Name: name, Port: number})
			}
			port := &device.Ports[len(device.Ports)-1]
			if err := setPortValue(port, reading); err != nil {
				return nil, err
			}
			continue
		}
		if err := setText(text, reading); err != nil {
			return nil, err
		}
	}
	return devices, nil
}

func isCounter(signalID string) bool {
	return strings.HasPrefix(signalID, "infiniband.counters.") || strings.HasPrefix(signalID, "infiniband.hw_counters.")
}

func readingError(reading *observation.Observation) error {
	failure := reading.GetCollectionError()
	// Targetless failures describe the whole collection, never an optional field.
	if reading.Target.GetInfiniBandDevice() != nil {
		switch reading.SignalId {
		case ibsignals.BoardID.ID(), ibsignals.HCAType.ID():
			if failure.Category == observation.CollectionErrorCategoryUnavailable {
				return nil
			}
		}
	}
	dir := path.Base(path.Dir(failure.Operation))
	if reading.Target.GetInfiniBandPort() != nil && isCounter(reading.SignalId) && (dir == "counters" || dir == "hw_counters") {
		switch failure.Category {
		case observation.CollectionErrorCategoryUnavailable, observation.CollectionErrorCategoryPermissionDenied, observation.CollectionErrorCategoryUnsupported:
			return nil
		}
	}
	return fmt.Errorf("collect InfiniBand %s (%s): %s", reading.SignalId, failure.Operation, failure.Detail)
}

func setText(dst *string, reading *observation.Observation) error {
	value, ok := reading.GetValue().GetKind().(*observation.Value_StringValue)
	if !ok {
		return fmt.Errorf("InfiniBand signal %s requires text", reading.SignalId)
	}
	*dst = value.StringValue
	return nil
}

func unsignedValue(reading *observation.Observation) (uint64, error) {
	switch number := reading.GetValue().GetKind().(type) {
	case *observation.Value_UintValue:
		return number.UintValue, nil
	case *observation.Value_IntValue:
		if number.IntValue < 0 {
			return 0, fmt.Errorf("negative InfiniBand value for %s", reading.SignalId)
		}
		return uint64(number.IntValue), nil
	default:
		return 0, fmt.Errorf("InfiniBand signal %s requires an integer", reading.SignalId)
	}
}

func setStateID(dst *uint, reading *observation.Observation) error {
	n, err := unsignedValue(reading)
	if err != nil {
		return err
	}
	if uint64(uint(n)) != n {
		return fmt.Errorf("InfiniBand state ID overflows uint for %s", reading.SignalId)
	}
	*dst = uint(n)
	return nil
}

func setPortValue(port *Port, reading *observation.Observation) error {
	var field **uint64
	switch reading.SignalId {
	case ibsignals.LinkLayer.ID():
		return setText(&port.LinkLayer, reading)
	case ibsignals.State.ID():
		return setStateID(&port.StateID, reading)
	case ibsignals.StateName.ID():
		return setText(&port.State, reading)
	case ibsignals.PhysicalState.ID():
		return setStateID(&port.PhysStateID, reading)
	case ibsignals.PhysicalStateName.ID():
		return setText(&port.PhysState, reading)
	case ibsignals.Rate.ID():
		n, err := unsignedValue(reading)
		if err != nil {
			return err
		}
		port.Rate = n
		return nil
	case ibsignals.RateGbps.ID():
		rate, ok := reading.GetValue().GetKind().(*observation.Value_DoubleValue)
		if !ok || rate.DoubleValue < 0 || math.IsInf(rate.DoubleValue, 0) || math.IsNaN(rate.DoubleValue) {
			return fmt.Errorf("invalid InfiniBand port rate for %s", reading.SignalId)
		}
		port.RateGBSec = rate.DoubleValue
		return nil
	case ibsignals.ExcessiveBufferOverrunErrors.ID():
		field = &port.Counters.ExcessiveBufferOverrunErrors
	case ibsignals.LinkDowned.ID():
		field = &port.Counters.LinkDowned
	case ibsignals.LinkErrorRecovery.ID():
		field = &port.Counters.LinkErrorRecovery
	case ibsignals.LocalLinkIntegrityErrors.ID():
		field = &port.Counters.LocalLinkIntegrityErrors
	case ibsignals.MulticastRcvPackets.ID():
		field = &port.Counters.MulticastRcvPackets
	case ibsignals.MulticastXmitPackets.ID():
		field = &port.Counters.MulticastXmitPackets
	case ibsignals.PortRcvConstraintErrors.ID():
		field = &port.Counters.PortRcvConstraintErrors
	case ibsignals.PortRcvData.ID():
		field = &port.Counters.PortRcvData
	case ibsignals.PortRcvDiscards.ID():
		field = &port.Counters.PortRcvDiscards
	case ibsignals.PortRcvErrors.ID():
		field = &port.Counters.PortRcvErrors
	case ibsignals.PortRcvPackets.ID():
		field = &port.Counters.PortRcvPackets
	case ibsignals.PortRcvRemotePhysicalErrors.ID():
		field = &port.Counters.PortRcvRemotePhysicalErrors
	case ibsignals.PortRcvSwitchRelayErrors.ID():
		field = &port.Counters.PortRcvSwitchRelayErrors
	case ibsignals.PortXmitConstraintErrors.ID():
		field = &port.Counters.PortXmitConstraintErrors
	case ibsignals.PortXmitData.ID():
		field = &port.Counters.PortXmitData
	case ibsignals.PortXmitDiscards.ID():
		field = &port.Counters.PortXmitDiscards
	case ibsignals.PortXmitPackets.ID():
		field = &port.Counters.PortXmitPackets
	case ibsignals.PortXmitWait.ID():
		field = &port.Counters.PortXmitWait
	case ibsignals.SymbolError.ID():
		field = &port.Counters.SymbolError
	case ibsignals.UnicastRcvPackets.ID():
		field = &port.Counters.UnicastRcvPackets
	case ibsignals.UnicastXmitPackets.ID():
		field = &port.Counters.UnicastXmitPackets
	case ibsignals.VL15Dropped.ID():
		field = &port.Counters.VL15Dropped
	case ibsignals.HardwareDuplicateRequest.ID():
		field = &port.HWCounters.DuplicateRequest
	case ibsignals.HardwareImpliedNakSeqErr.ID():
		field = &port.HWCounters.ImpliedNakSeqErr
	case ibsignals.HardwareLifespan.ID():
		field = &port.HWCounters.Lifespan
	case ibsignals.HardwareLocalAckTimeoutErr.ID():
		field = &port.HWCounters.LocalAckTimeoutErr
	case ibsignals.HardwareNpCnpSent.ID():
		field = &port.HWCounters.NpCnpSent
	case ibsignals.HardwareNpEcnMarkedRocePackets.ID():
		field = &port.HWCounters.NpEcnMarkedRocePackets
	case ibsignals.HardwareOutOfBuffer.ID():
		field = &port.HWCounters.OutOfBuffer
	case ibsignals.HardwareOutOfSequence.ID():
		field = &port.HWCounters.OutOfSequence
	case ibsignals.HardwarePacketSeqErr.ID():
		field = &port.HWCounters.PacketSeqErr
	case ibsignals.HardwareReqCqeError.ID():
		field = &port.HWCounters.ReqCqeError
	case ibsignals.HardwareReqCqeFlushError.ID():
		field = &port.HWCounters.ReqCqeFlushError
	case ibsignals.HardwareReqRemoteAccessErrors.ID():
		field = &port.HWCounters.ReqRemoteAccessErrors
	case ibsignals.HardwareReqRemoteInvalidRequest.ID():
		field = &port.HWCounters.ReqRemoteInvalidRequest
	case ibsignals.HardwareRespCqeError.ID():
		field = &port.HWCounters.RespCqeError
	case ibsignals.HardwareRespCqeFlushError.ID():
		field = &port.HWCounters.RespCqeFlushError
	case ibsignals.HardwareRespLocalLengthError.ID():
		field = &port.HWCounters.RespLocalLengthError
	case ibsignals.HardwareRespRemoteAccessErrors.ID():
		field = &port.HWCounters.RespRemoteAccessErrors
	case ibsignals.HardwareRnrNakRetryErr.ID():
		field = &port.HWCounters.RnrNakRetryErr
	case ibsignals.HardwareRoceAdpRetrans.ID():
		field = &port.HWCounters.RoceAdpRetrans
	case ibsignals.HardwareRoceAdpRetransTo.ID():
		field = &port.HWCounters.RoceAdpRetransTo
	case ibsignals.HardwareRoceSlowRestart.ID():
		field = &port.HWCounters.RoceSlowRestart
	case ibsignals.HardwareRoceSlowRestartCnps.ID():
		field = &port.HWCounters.RoceSlowRestartCnps
	case ibsignals.HardwareRoceSlowRestartTrans.ID():
		field = &port.HWCounters.RoceSlowRestartTrans
	case ibsignals.HardwareRpCnpHandled.ID():
		field = &port.HWCounters.RpCnpHandled
	case ibsignals.HardwareRpCnpIgnored.ID():
		field = &port.HWCounters.RpCnpIgnored
	case ibsignals.HardwareRxAtomicRequests.ID():
		field = &port.HWCounters.RxAtomicRequests
	case ibsignals.HardwareRxDctConnect.ID():
		field = &port.HWCounters.RxDctConnect
	case ibsignals.HardwareRxIcrcEncapsulated.ID():
		field = &port.HWCounters.RxIcrcEncapsulated
	case ibsignals.HardwareRxReadRequests.ID():
		field = &port.HWCounters.RxReadRequests
	case ibsignals.HardwareRxWriteRequests.ID():
		field = &port.HWCounters.RxWriteRequests
	default:
		return fmt.Errorf("unsupported InfiniBand signal %s", reading.SignalId)
	}
	n, err := unsignedValue(reading)
	if err != nil {
		return err
	}
	*field = &n
	return nil
}
