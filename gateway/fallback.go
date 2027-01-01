package gateway

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/idnteq/go-smsc/smpp"
)

// A pool with path map or diameter leads to a network gateway (ss7-gateway,
// diameter-gateway) that looks the subscriber up in the HLR or HSS before it
// delivers. fallback_on of the pool lists the results of that lookup on which a
// message goes to the route's next pool in the same attempt, as
// GW_5G_FALLBACK_ON does for the 5G module. It is the operator's routing
// policy: empty means never.
//
// Only a failure that the gateway reports for the lookup, or before it, counts:
// nothing was sent to the handset then. A message that may have reached the
// handset never goes to another pool.

// Conditions of fallback_on besides FallbackUnknownUser and FallbackAbsent.
const (
	FallbackNotDiameter = "not_diameter" // the HSS names only nodes without a Diameter identity: MAP needed
	FallbackNoLookup    = "no_lookup"    // the HLR or HSS could not be asked or did not answer
)

var poolFallbackConditions = []string{FallbackNotDiameter, FallbackNoLookup, FallbackUnknownUser, FallbackAbsent}

// validateFallback checks fallback_on.
func (cfg *SouthboundPoolConfig) validateFallback() error {
	if len(cfg.FallbackOn) > 0 && cfg.Path != PathMAP && cfg.Path != PathDiameter {
		return fmt.Errorf("pool %q: fallback_on needs path map or diameter", cfg.Name)
	}
	for i, c := range cfg.FallbackOn {
		switch {
		case !slices.Contains(poolFallbackConditions, c):
			return fmt.Errorf("pool %q: fallback_on: %q is not one of %s", cfg.Name, c, strings.Join(poolFallbackConditions, ", "))
		case c == FallbackNotDiameter && cfg.Path != PathDiameter:
			return fmt.Errorf("pool %q: fallback_on: %s needs path diameter", cfg.Name, c)
		case slices.Contains(cfg.FallbackOn[:i], c):
			return fmt.Errorf("pool %q: fallback_on: %q is listed twice", cfg.Name, c)
		}
	}
	return nil
}

// Layers of tagFailureCause in the answers of the network gateways, besides
// layerGateway.
const (
	layerMAP  = 1 // ss7-gateway: the code is the MAP error
	layer3GPP = 6 // diameter-gateway: the code is the Experimental-Result-Code
)

// Codes of diameter-gateway and ss7-gateway (their docs/error-mapping.md).
const (
	gwNotSent        = 302  // the request could not be sent
	gwNoDiameterNode = 315  // the serving node has no Diameter identity
	mapUnknown       = 1    // unknownSubscriber
	mapAbsentV2      = 27   // absentSubscriber of MAP v2
	diaUserUnknown   = 5001 // DIAMETER_ERROR_USER_UNKNOWN
	diaAbsentUser    = 5550 // DIAMETER_ERROR_ABSENT_USER
)

// lookupFallback returns the fallback_on condition that a negative response of
// a network gateway on path meets, "" for none.
func lookupFallback(path string, se *smpp.StatusError) string {
	cause := se.TLVs[tagFailureCause]
	if se.ConnectionLost || se.Status == statusOutcomeUnknown || len(cause) != 7 || cause[1] == classUnknown {
		return ""
	}
	stage, class, layer, code := cause[0], cause[1], cause[2], binary.BigEndian.Uint16(cause[3:])
	if layer == layerGateway {
		switch {
		case code == gwNoDiameterNode && stage == stageLookup && path == PathDiameter:
			return FallbackNotDiameter
		case (code == gwNotAvailable || code == gwNotSent) && (stage == stageLookup || stage == stageGateway):
			return FallbackNoLookup
		}
		return ""
	}
	if stage != stageLookup {
		return ""
	}
	switch {
	case path == PathMAP && layer == layerMAP:
		switch code {
		case mapUnknown:
			return FallbackUnknownUser
		case mapAbsentSubscriberSM, mapAbsentV2:
			return FallbackAbsent
		}
		return ""
	case path == PathDiameter && layer == layer3GPP:
		switch code {
		case diaUserUnknown:
			return FallbackUnknownUser
		case diaAbsentUser:
			return FallbackAbsent
		}
		return ""
	case class == classTemporary:
		// TCAP and SCCP, or Diameter and its connection: no answer of the HLR
		// or HSS came.
		return FallbackNoLookup
	}
	return ""
}

// refusedUnsent reports whether a network gateway refused a message before it
// did anything with it, because it stops or has no connection to the network.
func refusedUnsent(se *smpp.StatusError) bool {
	cause := se.TLVs[tagFailureCause]
	return !se.ConnectionLost && se.Status != statusOutcomeUnknown && len(cause) == 7 &&
		cause[0] == stageGateway && cause[1] == classTemporary && cause[2] == layerGateway &&
		binary.BigEndian.Uint16(cause[3:]) == gwNotAvailable
}

// notServed marks a response on which the router tries the route's next pool:
// one that fallback_on lists, or that the network gateway is not ready.
func (s *SMPPSubmitter) notServed(resp *smpp.SubmitResponse) *smpp.SubmitResponse {
	if resp == nil || s.Path() == PathSMPP {
		return resp
	}
	se, ok := resp.Error.(*smpp.StatusError)
	if !ok {
		return resp
	}
	if c := lookupFallback(s.path, se); c != "" && slices.Contains(s.fallbackOn, c) {
		return &smpp.SubmitResponse{Error: &notServedError{StatusError: se, Reason: c}}
	}
	if refusedUnsent(se) {
		return &smpp.SubmitResponse{Error: &notServedError{StatusError: se, Reason: reasonNotReady}}
	}
	return resp
}
