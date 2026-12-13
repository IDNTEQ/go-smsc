package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// Admin API for device tokens (under the admin JWT):
//
//	POST   /admin/api/devices       create; the response has the token, shown once
//	GET    /admin/api/devices       list with connection state, never tokens
//	DELETE /admin/api/devices/{id}  revoke; closes a live connection (4410)

// DeviceView is a device as the admin API shows it.
type DeviceView struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	MSISDN    string     `json:"msisdn"`
	ICCID     string     `json:"iccid,omitempty"`
	IMSI      string     `json:"imsi,omitempty"`
	Tunnel    bool       `json:"tunnel"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Token     string     `json:"token,omitempty"` // only in the create response
	DeviceState
}

func deviceView(d *Device) DeviceView {
	return DeviceView{ID: d.ID, Name: d.Name, MSISDN: d.MSISDN, ICCID: d.ICCID, IMSI: d.IMSI,
		Tunnel: d.Tunnel, CreatedAt: d.CreatedAt, ExpiresAt: d.ExpiresAt}
}

// SetDevices enables the device endpoints. gw may be nil when the device
// gateway is off (tokens can still be managed).
func (a *AdminAPI) SetDevices(store *DeviceStore, gw *DeviceGateway) {
	a.deviceStore = store
	a.deviceGW = gw
}

func (a *AdminAPI) devicesOff(w http.ResponseWriter) bool {
	if a.deviceStore == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "device gateway not configured"})
		return true
	}
	return false
}

func (a *AdminAPI) handleListDevices(w http.ResponseWriter, r *http.Request) {
	if a.devicesOff(w) {
		return
	}
	out := []DeviceView{}
	for _, d := range a.deviceStore.List() {
		v := deviceView(d)
		if a.deviceGW != nil {
			v.DeviceState = a.deviceGW.State(d.ID)
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *AdminAPI) handleCreateDevice(w http.ResponseWriter, r *http.Request) {
	if a.devicesOff(w) {
		return
	}
	var spec DeviceSpec
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&spec); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	spec.TokenSHA256 = "" // the API always generates the token
	d, token, err := a.deviceStore.Create(spec)
	switch {
	case errors.Is(err, ErrDeviceMSISDNTaken):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	case err != nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.logger.Info("device token created", zapDevice(d))
	v := deviceView(d)
	a.record(r, "device.create", v.ID, []string{"name: " + v.Name, "msisdn: " + v.MSISDN})
	v.Token = token
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, v)
}

func (a *AdminAPI) handleRevokeDevice(w http.ResponseWriter, r *http.Request) {
	if a.devicesOff(w) {
		return
	}
	id := r.PathValue("id")
	var err error
	if a.deviceGW != nil {
		_, err = a.deviceGW.Revoke(id)
	} else {
		_, err = a.deviceStore.Delete(id)
	}
	if errors.Is(err, ErrDeviceNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	a.record(r, "device.revoke", id, nil)
	w.WriteHeader(http.StatusNoContent)
}
