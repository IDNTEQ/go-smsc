package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Device is a handset app allowed to connect to the device gateway: the scope
// of one device token. Only the token's SHA-256 is stored.
type Device struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	MSISDN      string     `json:"msisdn"`
	ICCID       string     `json:"iccid,omitempty"`
	IMSI        string     `json:"imsi,omitempty"`
	Tunnel      bool       `json:"tunnel"`
	TokenSHA256 string     `json:"token_sha256"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
}

// Expired reports whether the device's token has expired at t.
func (d *Device) Expired(t time.Time) bool {
	return d.ExpiresAt != nil && !t.Before(*d.ExpiresAt)
}

// DeviceSpec is what an admin gives to create a device. Tunnel defaults to
// true when nil.
type DeviceSpec struct {
	Name      string     `json:"name"`
	MSISDN    string     `json:"msisdn"`
	ICCID     string     `json:"iccid,omitempty"`
	IMSI      string     `json:"imsi,omitempty"`
	Tunnel    *bool      `json:"tunnel,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// TokenSHA256 is used by the bootstrap file instead of a generated token.
	TokenSHA256 string `json:"token_sha256,omitempty"`
}

var (
	reDigits   = regexp.MustCompile(`^[0-9]{1,20}$`)
	reICCID    = regexp.MustCompile(`^[0-9]{6,22}$`)
	reIMSI     = regexp.MustCompile(`^[0-9]{6,15}$`)
	reTokenSHA = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ErrDeviceNotFound is returned for an unknown device id.
var ErrDeviceNotFound = errors.New("device not found")

// ErrDeviceMSISDNTaken is returned when another device holds the MSISDN.
var ErrDeviceMSISDNTaken = errors.New("another device holds this msisdn")

// normalizeMSISDN strips a leading '+'.
func normalizeMSISDN(s string) string { return strings.TrimPrefix(strings.TrimSpace(s), "+") }

// normalizeICCID upper-cases an ICCID and drops trailing F filler.
func normalizeICCID(s string) string {
	return strings.TrimRight(strings.ToUpper(strings.TrimSpace(s)), "F")
}

// validate normalizes the spec and checks its fields.
func (s *DeviceSpec) validate() error {
	s.Name = strings.TrimSpace(s.Name)
	s.MSISDN = normalizeMSISDN(s.MSISDN)
	s.ICCID = normalizeICCID(s.ICCID)
	s.IMSI = strings.TrimSpace(s.IMSI)
	s.TokenSHA256 = strings.ToLower(strings.TrimSpace(s.TokenSHA256))
	switch {
	case s.Name == "" || len(s.Name) > 64:
		return errors.New("name is required (at most 64 characters)")
	case !reDigits.MatchString(s.MSISDN):
		return errors.New("msisdn must be 1 to 20 digits")
	case s.ICCID != "" && !reICCID.MatchString(s.ICCID):
		return errors.New("iccid must be digits")
	case s.IMSI != "" && !reIMSI.MatchString(s.IMSI):
		return errors.New("imsi must be 6 to 15 digits")
	case s.TokenSHA256 != "" && !reTokenSHA.MatchString(s.TokenSHA256):
		return errors.New("token_sha256 must be 64 hex digits")
	}
	return nil
}

// HashDeviceToken returns the stored form of a device token: the lowercase
// hex SHA-256 of the token string.
func HashDeviceToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// newDeviceToken returns a fresh token: "dvt_" + 32 random bytes, base64url.
func newDeviceToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "dvt_" + base64.RawURLEncoding.EncodeToString(b), nil
}

func newDeviceID() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "dev_" + hex.EncodeToString(b), nil
}

// DeviceStore keeps devices in the store (key "device:{id}") with in-memory
// indexes by token hash and MSISDN.
type DeviceStore struct {
	store    *MessageStore
	mu       sync.RWMutex
	byID     map[string]*Device
	byHash   map[string]*Device
	byMSISDN map[string]*Device
	changed  chan struct{} // gets a token when another instance changed some
}

// NewDeviceStore loads the devices persisted in store.
func NewDeviceStore(store *MessageStore) (*DeviceStore, error) {
	ds := &DeviceStore{
		store:    store,
		byID:     map[string]*Device{},
		byHash:   map[string]*Device{},
		byMSISDN: map[string]*Device{},
		changed:  make(chan struct{}, 1),
	}
	store.onSettings(func() error {
		err := ds.read()
		select {
		case ds.changed <- struct{}{}:
		default:
		}
		return err
	})
	return ds, ds.read()
}

// read brings the devices to what is stored.
func (ds *DeviceStore) read() error {
	n := &DeviceStore{byID: map[string]*Device{}, byHash: map[string]*Device{}, byMSISDN: map[string]*Device{}}
	err := ds.store.ScanPrefix("device:", func(_ string, data []byte) error {
		var d Device
		if err := json.Unmarshal(data, &d); err != nil {
			return nil // skip malformed
		}
		n.index(&d)
		return nil
	})
	if err != nil {
		return err
	}
	ds.mu.Lock()
	defer ds.mu.Unlock()
	ds.byID, ds.byHash, ds.byMSISDN = n.byID, n.byHash, n.byMSISDN
	return nil
}

func (ds *DeviceStore) index(d *Device) {
	ds.byID[d.ID] = d
	ds.byHash[d.TokenSHA256] = d
	ds.byMSISDN[d.MSISDN] = d
}

func (ds *DeviceStore) unindex(d *Device) {
	delete(ds.byID, d.ID)
	delete(ds.byHash, d.TokenSHA256)
	if ds.byMSISDN[d.MSISDN] == d {
		delete(ds.byMSISDN, d.MSISDN)
	}
}

// Create adds a device. Without spec.TokenSHA256 it generates a token and
// returns it (the only time it is available); otherwise the token is "".
func (ds *DeviceStore) Create(spec DeviceSpec) (*Device, string, error) {
	if err := spec.validate(); err != nil {
		return nil, "", err
	}
	token := ""
	hash := spec.TokenSHA256
	if hash == "" {
		var err error
		if token, err = newDeviceToken(); err != nil {
			return nil, "", err
		}
		hash = HashDeviceToken(token)
	}
	id, err := newDeviceID()
	if err != nil {
		return nil, "", err
	}
	d := &Device{ID: id, Name: spec.Name, MSISDN: spec.MSISDN, ICCID: spec.ICCID, IMSI: spec.IMSI,
		Tunnel: spec.Tunnel == nil || *spec.Tunnel, TokenSHA256: hash, CreatedAt: time.Now().UTC(), ExpiresAt: spec.ExpiresAt}

	ds.mu.Lock()
	defer ds.mu.Unlock()
	if _, ok := ds.byMSISDN[d.MSISDN]; ok {
		return nil, "", ErrDeviceMSISDNTaken
	}
	if _, ok := ds.byHash[hash]; ok {
		return nil, "", errors.New("token already in use")
	}
	if err := ds.store.SetJSON("device:"+d.ID, d); err != nil {
		return nil, "", err
	}
	ds.index(d)
	return d.clone(), token, nil
}

// Apply makes the store hold a device as the bootstrap file describes it
// (spec.TokenSHA256 is required): a device with that token hash is updated in
// place, a device holding the MSISDN with another token is replaced. It
// returns the device and the replaced one, if any.
func (ds *DeviceStore) Apply(spec DeviceSpec) (d, replaced *Device, err error) {
	if err := spec.validate(); err != nil {
		return nil, nil, err
	}
	if spec.TokenSHA256 == "" {
		return nil, nil, errors.New("token_sha256 is required")
	}
	ds.mu.Lock()
	if cur, ok := ds.byHash[spec.TokenSHA256]; ok {
		defer ds.mu.Unlock()
		if other, ok := ds.byMSISDN[spec.MSISDN]; ok && other != cur {
			return nil, nil, ErrDeviceMSISDNTaken
		}
		upd := cur.clone()
		upd.Name, upd.MSISDN, upd.ICCID, upd.IMSI = spec.Name, spec.MSISDN, spec.ICCID, spec.IMSI
		upd.Tunnel = spec.Tunnel == nil || *spec.Tunnel
		upd.ExpiresAt = spec.ExpiresAt
		if err := ds.store.SetJSON("device:"+upd.ID, upd); err != nil {
			return nil, nil, err
		}
		ds.unindex(cur)
		ds.index(upd)
		return upd.clone(), nil, nil
	}
	old := ds.byMSISDN[spec.MSISDN]
	ds.mu.Unlock()
	if old != nil {
		if _, err := ds.Delete(old.ID); err != nil {
			return nil, nil, err
		}
		replaced = old.clone()
	}
	d, _, err = ds.Create(spec)
	return d, replaced, err
}

// Delete removes a device and returns it.
func (ds *DeviceStore) Delete(id string) (*Device, error) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	d, ok := ds.byID[id]
	if !ok {
		return nil, ErrDeviceNotFound
	}
	if err := ds.store.DeleteKey("device:" + id); err != nil {
		return nil, err
	}
	ds.unindex(d)
	return d.clone(), nil
}

// Authenticate returns the device for a presented token, or an error if the
// token is unknown or expired. The error never contains the token.
func (ds *DeviceStore) Authenticate(token string, now time.Time) (*Device, error) {
	if !strings.HasPrefix(token, "dvt_") || len(token) > 128 {
		return nil, errors.New("invalid device token")
	}
	ds.mu.RLock()
	d, ok := ds.byHash[HashDeviceToken(token)]
	ds.mu.RUnlock()
	if !ok || d.Expired(now) {
		return nil, errors.New("invalid device token")
	}
	return d.clone(), nil
}

// Get returns a device by id.
func (ds *DeviceStore) Get(id string) (*Device, bool) {
	ds.mu.RLock()
	defer ds.mu.RUnlock()
	d, ok := ds.byID[id]
	if !ok {
		return nil, false
	}
	return d.clone(), true
}

// ByMSISDN returns the device that receives messages for msisdn.
func (ds *DeviceStore) ByMSISDN(msisdn string) (*Device, bool) {
	ds.mu.RLock()
	defer ds.mu.RUnlock()
	d, ok := ds.byMSISDN[normalizeMSISDN(msisdn)]
	if !ok {
		return nil, false
	}
	return d.clone(), true
}

// List returns all devices sorted by name, without token hashes.
func (ds *DeviceStore) List() []*Device {
	ds.mu.RLock()
	out := make([]*Device, 0, len(ds.byID))
	for _, d := range ds.byID {
		c := d.clone()
		c.TokenSHA256 = ""
		out = append(out, c)
	}
	ds.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (d *Device) clone() *Device {
	c := *d
	if d.ExpiresAt != nil {
		t := *d.ExpiresAt
		c.ExpiresAt = &t
	}
	return &c
}

// zapDevice is a log field for a device (never its token hash).
func zapDevice(d *Device) zap.Field { return zap.String("device", d.String()) }

// String is a log-safe description of the device (never the token hash).
func (d *Device) String() string { return fmt.Sprintf("%s (%s, %s)", d.Name, d.ID, d.MSISDN) }
