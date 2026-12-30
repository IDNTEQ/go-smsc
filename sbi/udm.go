package sbi

import (
	"context"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// SmsfRegistration is an SMSF registered for a UE (TS 29.503 6.2.6.2.8).
type SmsfRegistration struct {
	SmsfInstanceID   string                     `json:"smsfInstanceId"`
	SmsfSetID        string                     `json:"smsfSetId,omitempty"`
	PlmnID           *PlmnID                    `json:"plmnId,omitempty"`
	SmsfMAPAddress   string                     `json:"smsfMAPAddress,omitempty"`
	SmsfDiameterAddr *NetworkNodeDiameterAddres `json:"smsfDiameterAddress,omitempty"`
	SmsfSbiSupInd    bool                       `json:"smsfSbiSupInd,omitempty"`
	UeMemoryAvailInd bool                       `json:"ueMemoryAvailableInd,omitempty"`
}

// NetworkNodeDiameterAddres is a Diameter name and realm (TS 29.503 6.2.6.2.15).
type NetworkNodeDiameterAddres struct {
	Name  string `json:"name"`
	Realm string `json:"realm"`
}

// IPSMGWRegistration is the IP-SM-GW serving a UE (TS 29.503 6.2.6.2.20).
type IPSMGWRegistration struct {
	IPSMGWMapAddress      string                     `json:"ipSmGwMapAddress,omitempty"`
	IPSMGWDiameterAddress *NetworkNodeDiameterAddres `json:"ipSmGwDiameterAddress,omitempty"`
	IPSMGWIPv4            string                     `json:"ipsmgwIpv4,omitempty"`
	IPSMGWIPv6            string                     `json:"ipsmgwIpv6,omitempty"`
	IPSMGWFqdn            string                     `json:"ipsmgwFqdn,omitempty"`
	NFInstanceID          string                     `json:"nfInstanceId,omitempty"`
	UnriIndicator         bool                       `json:"unriIndicator,omitempty"`
	IPSMGWSbiSupInd       bool                       `json:"ipSmGwSbiSupInd,omitempty"`
}

// IPSMGWInfo is the IP-SM-GW part of the routing information (TS 29.503
// 6.2.6.2.30).
type IPSMGWInfo struct {
	IPSMGWRegistration *IPSMGWRegistration `json:"ipSmGwRegistration,omitempty"`
	IPSMGWGuidance     *IPSMGWGuidance     `json:"ipSmGwGuidance,omitempty"`
}

// IPSMGWGuidance holds the IP-SM-GW's delivery times (TS 29.503 6.2.6.2.31).
type IPSMGWGuidance struct {
	MinDeliveryTime    int `json:"minDeliveryTime"`
	RecommDeliveryTime int `json:"recommDeliveryTime"`
}

// SMSRouterInfo is the SMS Router configured at the UDM (TS 29.503 6.2.6.2.32).
type SMSRouterInfo struct {
	NFInstanceID    string                     `json:"nfInstanceId,omitempty"`
	DiameterAddress *NetworkNodeDiameterAddres `json:"diameterAddress,omitempty"`
	MapAddress      string                     `json:"mapAddress,omitempty"`
	RouterIPv4      string                     `json:"routerIpv4,omitempty"`
	RouterIPv6      string                     `json:"routerIpv6,omitempty"`
	RouterFqdn      string                     `json:"routerFqdn,omitempty"`
}

// RoutingInfoSmRequest is the body of send-routing-info-sm (TS 29.503
// 6.2.6.2.28).
type RoutingInfoSmRequest struct {
	IPSMGWInd         bool   `json:"ipSmGwInd,omitempty"`
	CorrelationID     string `json:"correlationId,omitempty"`
	SupportedFeatures string `json:"supportedFeatures,omitempty"`
}

// RoutingInfoSmResponse is the routing information for MT SMS (TS 29.503
// 6.2.6.2.29).
type RoutingInfoSmResponse struct {
	SUPI        string            `json:"supi,omitempty"`
	Smsf3Gpp    *SmsfRegistration `json:"smsf3Gpp,omitempty"`
	SmsfNon3Gpp *SmsfRegistration `json:"smsfNon3Gpp,omitempty"`
	IPSMGW      *IPSMGWInfo       `json:"ipSmGw,omitempty"`
	SMSRouter   *SMSRouterInfo    `json:"smsRouter,omitempty"`
}

// UDM is a client of one UDM's services an SMS-GMSC and SMS-IWMSC use.
type UDM struct {
	Root   string
	Client *Client
}

func (u *UDM) url(api, rest string) string {
	return strings.TrimSuffix(u.Root, "/") + "/" + api + "/" + rest
}

// SendRoutingInfoForSM is Nudm_UECM_SendRoutingInfoForSM (TS 29.503
// 5.3.2.13): the SMSFs, IP-SM-GW and SMS Router that can take an MT SMS for
// the UE. No node: 404 ABSENT_SUBSCRIBER_SM; unknown: 404 USER_NOT_FOUND.
func (u *UDM) SendRoutingInfoForSM(ctx context.Context, c Consumer, gpsi string, req *RoutingInfoSmRequest) (*RoutingInfoSmResponse, error) {
	if req == nil {
		req = &RoutingInfoSmRequest{}
	}
	var out RoutingInfoSmResponse
	_, err := u.Client.JSON(ctx, &Request{
		Op:           "Nudm_UECM_SendRoutingInfoForSM",
		Method:       http.MethodPost,
		URL:          u.url("nudm-uecm/"+apiVersionNudmUECM, url.PathEscape(gpsi)+"/registrations/send-routing-info-sm"),
		Consumer:     c,
		TargetNFType: NFTypeUDM,
		Scope:        ServiceNudmUECM,
	}, req, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// SmDeliveryStatus is the body of sm-delivery-status (TS 29.503 6.9.6.2.2).
type SmDeliveryStatus struct {
	GPSI           string `json:"gpsi"`
	SmStatusReport string `json:"smStatusReport"`
}

// ReportSMDeliveryStatus is Nudm_ReportSMDeliveryStatus_Request (TS 29.503
// 5.10.2).
func (u *UDM) ReportSMDeliveryStatus(ctx context.Context, c Consumer, gpsi, report string) error {
	_, err := u.Client.JSON(ctx, &Request{
		Op:           "Nudm_ReportSMDeliveryStatus_Request",
		Method:       http.MethodPost,
		URL:          u.url("nudm-rsds/v1", url.PathEscape(gpsi)+"/sm-delivery-status"),
		Consumer:     c,
		TargetNFType: NFTypeUDM,
		Scope:        ServiceNudmRSDS,
	}, &SmDeliveryStatus{GPSI: gpsi, SmStatusReport: report}, nil)
	return err
}

// Event types of Nudm_EventExposure for an SMS-GMSC (TS 29.503 6.4.6.3.3).
const (
	EventUEReachabilityForSMS   = "UE_REACHABILITY_FOR_SMS"
	EventUEMemoryAvailableForSM = "UE_MEMORY_AVAILABLE_FOR_SMS"
	ReachabilityForSMSOverNAS   = "REACHABILITY_FOR_SMS_OVER_NAS"
	ReachabilityForSMSOverIP    = "REACHABILITY_FOR_SMS_OVER_IP"
)

// EeSubscription is the body of an event exposure subscription (TS 29.503
// 6.4.6.2.2).
type EeSubscription struct {
	CallbackReference        string                             `json:"callbackReference"`
	MonitoringConfigurations map[string]MonitoringConfiguration `json:"monitoringConfigurations"`
	ReportingOptions         *ReportingOptions                  `json:"reportingOptions,omitempty"`
	SupportedFeatures        string                             `json:"supportedFeatures,omitempty"`
	SubscriptionID           string                             `json:"subscriptionId,omitempty"`
	NotifyCorrelationID      string                             `json:"notifyCorrelationId,omitempty"`
	GPSI                     string                             `json:"gpsi,omitempty"`
}

// MonitoringConfiguration is one event of a subscription (TS 29.503 6.4.6.2.3).
type MonitoringConfiguration struct {
	EventType             string `json:"eventType"`
	ImmediateFlag         bool   `json:"immediateFlag,omitempty"`
	ReachabilityForSmsCfg string `json:"reachabilityForSmsCfg,omitempty"`
}

// ReportingOptions (TS 29.503 6.4.6.2.4).
type ReportingOptions struct {
	MaxNumOfReports int    `json:"maxNumOfReports,omitempty"`
	Expiry          string `json:"expiry,omitempty"`
}

// CreatedEeSubscription is the answer to a subscription (TS 29.503 6.4.6.2.5).
type CreatedEeSubscription struct {
	EeSubscription EeSubscription     `json:"eeSubscription"`
	EventReports   []MonitoringReport `json:"eventReports,omitempty"`
}

// MonitoringReport is one notified event (TS 29.503 6.4.6.2.6).
type MonitoringReport struct {
	ReferenceID              int                       `json:"referenceId"`
	EventType                string                    `json:"eventType"`
	GPSI                     string                    `json:"gpsi,omitempty"`
	TimeStamp                string                    `json:"timeStamp"`
	ReachabilityForSmsReport *ReachabilityForSmsReport `json:"reachabilityForSmsReport,omitempty"`
}

// ReachabilityForSmsReport (TS 29.503 6.4.6.2.x).
type ReachabilityForSmsReport struct {
	SmsfAccessType      string `json:"smsfAccessType"`
	MaxAvailabilityTime string `json:"maxAvailabilityTime,omitempty"`
}

// CreateEeSubscription is Nudm_EventExposure_Subscribe (TS 29.503 5.6.2.2).
// It returns the subscription id: the last segment of Location, else the
// one in the answer.
func (u *UDM) CreateEeSubscription(ctx context.Context, c Consumer, ueIdentity string, sub *EeSubscription) (id string, created *CreatedEeSubscription, err error) {
	var out CreatedEeSubscription
	resp, err := u.Client.JSON(ctx, &Request{
		Op:           "Nudm_EventExposure_Subscribe",
		Method:       http.MethodPost,
		URL:          u.url("nudm-ee/v1", url.PathEscape(ueIdentity)+"/ee-subscriptions"),
		Consumer:     c,
		TargetNFType: NFTypeUDM,
		Scope:        ServiceNudmEE,
	}, sub, &out)
	if err != nil {
		return "", nil, err
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		if lu, err := url.Parse(loc); err == nil {
			id = path.Base(lu.Path)
		}
	}
	if id == "" || id == "." || id == "/" {
		id = out.EeSubscription.SubscriptionID
	}
	return id, &out, nil
}

// DeleteEeSubscription is Nudm_EventExposure_Unsubscribe (TS 29.503 5.6.2.3).
func (u *UDM) DeleteEeSubscription(ctx context.Context, c Consumer, ueIdentity, id string) error {
	_, err := u.Client.Do(ctx, &Request{
		Op:           "Nudm_EventExposure_Unsubscribe",
		Method:       http.MethodDelete,
		URL:          u.url("nudm-ee/v1", url.PathEscape(ueIdentity)+"/ee-subscriptions/"+url.PathEscape(id)),
		Consumer:     c,
		TargetNFType: NFTypeUDM,
		Scope:        ServiceNudmEE,
	})
	return err
}

// AccessAndMobilitySubscriptionData is the part of am-data go-smsc reads
// (TS 29.503 6.1.6.2.4).
type AccessAndMobilitySubscriptionData struct {
	GPSIs []string `json:"gpsis,omitempty"`
}

// GetAmData is Nudm_SDM_Get of the access and mobility subscription data
// (TS 29.503 5.2.2.2.3), which lists the UE's GPSIs.
func (u *UDM) GetAmData(ctx context.Context, c Consumer, supi string) (*AccessAndMobilitySubscriptionData, error) {
	var out AccessAndMobilitySubscriptionData
	_, err := u.Client.JSON(ctx, &Request{
		Op:           "Nudm_SDM_Get",
		Method:       http.MethodGet,
		URL:          u.url("nudm-sdm/v2", url.PathEscape(supi)+"/am-data"),
		Consumer:     c,
		TargetNFType: NFTypeUDM,
		Scope:        ServiceNudmSDM,
	}, nil, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// MSISDNOf returns the digits of the first msisdn- GPSI, "" if none.
func MSISDNOf(gpsis ...string) string {
	for _, g := range gpsis {
		if d, ok := strings.CutPrefix(g, "msisdn-"); ok && isDigits(d) {
			return d
		}
	}
	return ""
}

// GPSIOf returns the GPSI of an MSISDN: "msisdn-" and the digits without "+".
func GPSIOf(msisdn string) string { return "msisdn-" + strings.TrimPrefix(msisdn, "+") }
