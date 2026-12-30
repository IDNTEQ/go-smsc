// Package sbi is the 5G service based interface (SBI) side of SMS in go-smsc:
// the HTTP/2 client and server rules of TS 29.500, the multipart/related bodies
// with an application/vnd.3gpp.sms part, problem details, the NRF (registration,
// heartbeat, discovery, OAuth2 access tokens), the UDM operations an SMS-GMSC
// uses and the SMS transfer operations of the SMSF, IP-SM-GW and SMS-IWMSC, and
// the SMS relay (RP) and control (CP) layer messages of TS 24.011 that the
// binary parts carry.
//
// Implemented (3GPP Release 18; OpenAPI files of the same versions):
//
//	TS 23.540 V18.4.0  service based SMS, stage 2
//	TS 29.540 V18.5.0  Nsmsf_SMService MtForwardSm      POST {apiRoot}/nsmsf-sms/v2/ue-contexts/{supi}/send-mt-sms
//	TS 29.577 V18.4.0  Nipsmgw_SMService MtForwardSm    POST {apiRoot}/nipsmgw-smservice/v1/mt-sm-infos/{gpsi}/sendsms
//	                   Nrouter_SMService MtForwardSm    POST {apiRoot}/nrouter-smservice/v1/mt-sm-infos/{gpsi}/sendsms
//	TS 29.579 V18.4.0  Niwmsc_SMService MoForwardSm     POST {apiRoot}/niwmsc-smservice/v1/mo-sm-infos/{supi}/sendsms (served)
//	TS 29.503 V18.13.0 Nudm_UECM SendRoutingInfoForSM   POST {apiRoot}/nudm-uecm/v1/{gpsi}/registrations/send-routing-info-sm
//	                   Nudm_ReportSMDeliveryStatus      POST {apiRoot}/nudm-rsds/v1/{gpsi}/sm-delivery-status
//	                   Nudm_EventExposure Subscribe     POST {apiRoot}/nudm-ee/v1/{gpsi}/ee-subscriptions (UE_REACHABILITY_FOR_SMS, UE_MEMORY_AVAILABLE_FOR_SMS)
//	                   Nudm_EventExposure Unsubscribe   DELETE {apiRoot}/nudm-ee/v1/{gpsi}/ee-subscriptions/{subscriptionId}
//	                   Nudm_SDM Get (am-data, gpsis)    GET {apiRoot}/nudm-sdm/v2/{supi}/am-data
//	TS 29.510 V18.11.0 Nnrf_NFManagement register, heartbeat, deregister; Nnrf_NFDiscovery; Nnrf_AccessToken
//	TS 29.500 V18.10.0 HTTP/2, headers, problem details, redirection (ES3XX)
//	TS 29.501 V18.7.0  resource URI structure
//	TS 24.011          RP-DATA, RP-ACK, RP-ERROR, RP-SMMA; CP-DATA, CP-ACK, CP-ERROR
package sbi
