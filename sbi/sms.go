package sbi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SmsData is the request of MtForwardSm and MoForwardSm (TS 29.577
// 6.1.6.2.4, used by TS 29.540 and TS 29.579).
type SmsData struct {
	SmsPayload RefToBinaryData `json:"smsPayload"`
}

// SmsDeliveryData is the answer of MtForwardSm and MoForwardSm: the
// delivery report (TS 29.577 6.1.6.2.5).
type SmsDeliveryData struct {
	SmsPayload RefToBinaryData `json:"smsPayload"`
}

// MTTarget is where an MT SMS goes: an SMSF over NAS, an IP-SM-GW or an SMS
// Router.
type MTTarget int

const (
	TargetSMSF MTTarget = iota
	TargetIPSMGW
	TargetSMSRouter
)

func (t MTTarget) String() string {
	return [...]string{"smsf", "ipsmgw", "smsrouter"}[t]
}

// NFType returns the NF type of the target.
func (t MTTarget) NFType() string {
	return [...]string{NFTypeSMSF, NFTypeIPSMGW, NFTypeSMSRtr}[t]
}

// Service returns the service name of the target's MtForwardSm.
func (t MTTarget) Service() string {
	return [...]string{ServiceNsmsfSMS, ServiceNipsmgwSMS, ServiceNrouterSMS}[t]
}

// Op returns the operation name of the target's MtForwardSm.
func (t MTTarget) Op() string {
	return [...]string{"Nsmsf_SMService_MtForwardSm", "Nipsmgw_SMService_MtForwardSm", "Nrouter_SMService_MtForwardSm"}[t]
}

// MTURL returns the URL of MtForwardSm on the target at apiRoot root. The
// SMSF resource is the UE context by SUPI (TS 29.540 6.1.3.3.4.3); the
// IP-SM-GW and SMS Router resources are by GPSI (TS 29.577 6.1.3.3.4.2,
// 6.2.3.3.4.2).
func (t MTTarget) MTURL(root, supi, gpsi string) string {
	root = strings.TrimSuffix(root, "/")
	switch t {
	case TargetSMSF:
		return root + "/nsmsf-sms/" + apiVersionNsmsf + "/ue-contexts/" + url.PathEscape(supi) + "/send-mt-sms"
	case TargetIPSMGW:
		return root + "/nipsmgw-smservice/" + apiVersionNipsmgw + "/mt-sm-infos/" + url.PathEscape(gpsi) + "/sendsms"
	default:
		return root + "/nrouter-smservice/v1/mt-sm-infos/" + url.PathEscape(gpsi) + "/sendsms"
	}
}

// ErrNoReport is an answer to MtForwardSm or MoForwardSm without the
// delivery report it must carry.
var ErrNoReport = errors.New("answer without a delivery report")

// MtForwardSm sends an MT SMS payload (an RP-DATA, or a CP-DATA around one)
// to the target and returns the binary payload of the delivery report the
// answer carries (RP-ACK or RP-ERROR, possibly in a CP-DATA).
func MtForwardSm(ctx context.Context, c *Client, consumer Consumer, t MTTarget, root, supi, gpsi string, payload []byte, timeout time.Duration) ([]byte, error) {
	jb, _ := json.Marshal(SmsData{SmsPayload: RefToBinaryData{ContentID: SMSContentID}})
	ct, body, err := EncodeMultipart(jb, ContentTypeSMS, SMSContentID, payload)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(ctx, &Request{
		Op:           t.Op(),
		Method:       http.MethodPost,
		URL:          t.MTURL(root, supi, gpsi),
		Consumer:     consumer,
		TargetNFType: t.NFType(),
		Scope:        t.Service(),
		ContentType:  ct,
		Body:         body,
		Accept:       ContentTypeMultipar + ", " + ContentTypeJSON + ", " + ContentTypeProblem,
		Timeout:      timeout,
	})
	if err != nil {
		return nil, err
	}
	report, err := DeliveryReport(resp.Header.Get("Content-Type"), resp.Body)
	if err != nil {
		return nil, &TransportError{Op: t.Op(), Sent: true, Err: err}
	}
	return report, nil
}

// DeliveryReport reads the binary delivery report of an SmsDeliveryData
// answer.
func DeliveryReport(contentType string, body []byte) ([]byte, error) {
	mp, err := ParseMultipart(contentType, body)
	if err != nil {
		return nil, err
	}
	var d SmsDeliveryData
	if err := json.Unmarshal(mp.JSON, &d); err != nil {
		return nil, fmt.Errorf("SmsDeliveryData: %w", err)
	}
	p, ok := mp.Part(&d.SmsPayload)
	if !ok || len(p.Data) == 0 {
		return nil, ErrNoReport
	}
	return p.Data, nil
}

// MOURLPath is the path pattern of Niwmsc_SMService_MoForwardSm (TS 29.579
// 6.1.3.2.4.2, OpenAPI annex) for http.ServeMux.
const MOURLPath = "/niwmsc-smservice/" + apiVersionNiwmsc + "/mo-sm-infos/{supi}/sendsms"
