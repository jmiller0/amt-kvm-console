package amt

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman"
	"github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman/cim/power"
	"github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman/client"
)

// PowerActions maps action names to CIM_PowerManagementService.RequestPowerStateChange values.
var PowerActions = map[string]int{"on": 2, "cycle": 5, "off": 8, "reset": 10}

// PowerStates names CIM_AssociatedPowerManagementService.PowerState values.
var PowerStates = map[int]string{
	2: "on", 3: "sleep-light", 4: "sleep-deep", 6: "off-hard", 7: "hibernate",
	8: "off-soft", 9: "power-cycle", 13: "off-hard-graceful",
}

// WSMan issues WS-Man calls over the verified dialer.
type WSMan struct {
	Dialer   *Dialer
	Username string
	Password string
}

func (w *WSMan) messages() wsman.Messages {
	// The library's HTTP target dials through our transport, so its own TLS
	// settings (and InsecureSkipVerify) never come into play.
	transport := &http.Transport{
		DialTLSContext:    w.Dialer.DialContext,
		MaxIdleConns:      2,
		IdleConnTimeout:   30 * time.Second,
		ForceAttemptHTTP2: false,
	}
	return wsman.NewMessages(client.Parameters{
		Target:    w.Dialer.Address,
		Username:  w.Username,
		Password:  w.Password,
		UseDigest: true,
		UseTLS:    true,
		Transport: transport,
		Timeout:   30 * time.Second,
	})
}

// call runs fn in a goroutine so ctx can bound it (the library has no context API).
func call[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type res struct {
		v   T
		err error
	}
	ch := make(chan res, 1)
	go func() {
		v, err := fn()
		ch <- res{v, err}
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// Hostname reads AMT_GeneralSettings.HostName (a cheap authenticated probe).
func (w *WSMan) Hostname(ctx context.Context) (string, error) {
	return call(ctx, func() (string, error) {
		r, err := w.messages().AMT.GeneralSettings.Get()
		if err != nil {
			return "", err
		}
		return r.Body.GetResponse.HostName, nil
	})
}

// PowerState returns the numeric CIM power state.
func (w *WSMan) PowerState(ctx context.Context) (int, error) {
	return call(ctx, func() (int, error) {
		m := w.messages()
		e, err := m.CIM.ServiceAvailableToElement.Enumerate()
		if err != nil {
			return 0, fmt.Errorf("enumerate power state: %w", err)
		}
		p, err := m.CIM.ServiceAvailableToElement.Pull(e.Body.EnumerateResponse.EnumerationContext)
		if err != nil {
			return 0, fmt.Errorf("pull power state: %w", err)
		}
		items := p.Body.PullResponse.AssociatedPowerManagementService
		if len(items) == 0 {
			return 0, fmt.Errorf("AMT reported no power state")
		}
		return int(items[0].PowerState), nil
	})
}

// Power requests a state change; action is a PowerActions key.
func (w *WSMan) Power(ctx context.Context, action string) error {
	state, ok := PowerActions[action]
	if !ok {
		return fmt.Errorf("unknown power action %q", action)
	}
	_, err := call(ctx, func() (struct{}, error) {
		r, err := w.messages().CIM.PowerManagementService.RequestPowerStateChange(power.PowerState(state))
		if err != nil {
			return struct{}{}, err
		}
		if rv := r.Body.RequestPowerStateChangeResponse.ReturnValue; rv != 0 {
			return struct{}{}, fmt.Errorf("AMT refused %s (ReturnValue %d)", action, rv)
		}
		return struct{}{}, nil
	})
	return err
}
