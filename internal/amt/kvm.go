package amt

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Srv-02/openlamt/internal/kvm"
	redirection "github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman/amt/redirection"
	cimkvm "github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman/cim/kvm"
	optin "github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman/ips/optin"
)

const redirectionServiceNS = "http://intel.com/wbem/wscim/1/amt-schema/1/AMT_RedirectionService"

// ConsentPrompt asks the user for the consent code AMT shows on the device screen (CCM).
type ConsentPrompt interface{ ConsentCode() (string, error) }

var (
	ErrConsentRequired    = errors.New("user consent required but no prompt available")
	ErrInvalidConsentCode = errors.New("consent code must be six digits")
)

// ConsentError is returned when the device rejects a consent step. Step is "StartOptIn" or "SendOptInCode".
type ConsentError struct {
	Step        string
	ReturnValue int
}

func (e *ConsentError) Error() string {
	return fmt.Sprintf("user consent %s failed: device returned ReturnValue %d", e.Step, e.ReturnValue)
}

// KVMError is returned when the device rejects a KVM activation step.
type KVMError struct {
	Step        string
	ReturnValue int
}

func (e *KVMError) Error() string {
	return fmt.Sprintf("kvm %s failed: device returned ReturnValue %d", e.Step, e.ReturnValue)
}

// RedirectionOffError: a redirection feature is off on the device and Config.NeverEnable (or,
// for the listener, Config.NeverEnableListener) forbids switching it on. Feature is "redirection" (the listener KVM, SOL and IDE-R need),
// "KVM", "SOL" or "IDE-R". Nothing was written.
type RedirectionOffError struct{ Feature string }

func (e *RedirectionOffError) Error() string {
	return fmt.Sprintf("%s is disabled on the device and may not be enabled", e.Feature)
}

// ensureListener reads AMT_RedirectionService and enables the redirection listener when needed.
// A cancelled ctx stops it before the Put.
func (d *Device) ensureListener(ctx context.Context) (redirection.RedirectionResponse, error) {
	rs, err := d.msgs.AMT.RedirectionService.Get()
	if err != nil {
		return redirection.RedirectionResponse{}, fmt.Errorf("get redirection service: %w", err)
	}
	cur := rs.Body.GetAndPutResponse
	if cur.Name == "" {
		return cur, fmt.Errorf("get redirection service: %w: AMT_RedirectionService", ErrIncompleteResponse)
	}
	if !cur.ListenerEnabled {
		if d.cfg.NeverEnable || d.cfg.NeverEnableListener {
			return cur, &RedirectionOffError{Feature: "redirection"}
		}
		if err := ctx.Err(); err != nil {
			return cur, err
		}
		_, err := d.msgs.AMT.RedirectionService.Put(&redirection.RedirectionRequest{
			H:                       redirectionServiceNS,
			CreationClassName:       cur.CreationClassName,
			ElementName:             cur.ElementName,
			EnabledState:            cur.EnabledState,
			ListenerEnabled:         true,
			Name:                    cur.Name,
			SystemCreationClassName: cur.SystemCreationClassName,
			SystemName:              cur.SystemName,
		})
		if err != nil {
			return cur, fmt.Errorf("enable redirection listener: %w", err)
		}
	}
	return cur, nil
}

// EnableKVM makes the redirection listener and the KVM SAP available, writing only when needed.
func (d *Device) EnableKVM() error { return d.enableKVM(context.Background()) }

// enableKVM is EnableKVM; a cancelled ctx stops it before each write (issue #160).
func (d *Device) enableKVM(ctx context.Context) error {
	if _, err := d.ensureListener(ctx); err != nil {
		return err
	}

	sap, err := d.msgs.CIM.KVMRedirectionSAP.Get()
	if err != nil {
		return fmt.Errorf("get kvm redirection sap: %w", err)
	}
	if sap.Body.GetResponse.CreationClassName == "" {
		return fmt.Errorf("get kvm redirection sap: %w: CIM_KVMRedirectionSAP", ErrIncompleteResponse)
	}
	switch sap.Body.GetResponse.EnabledState {
	case cimkvm.EnabledStateEnabled, cimkvm.EnabledStateEnabledButOffline:
		return nil
	}
	if d.cfg.NeverEnable {
		return &RedirectionOffError{Feature: "KVM"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	resp, err := d.msgs.CIM.KVMRedirectionSAP.RequestStateChange(cimkvm.RedirectionSAPEnable)
	if err != nil {
		return fmt.Errorf("enable kvm redirection sap: %w", err)
	}
	if resp.Message == nil || !strings.Contains(resp.XMLOutput, "RequestStateChange_OUTPUT") {
		return fmt.Errorf("enable kvm redirection sap: %w: RequestStateChange_OUTPUT", ErrIncompleteResponse)
	}
	if rv := int(resp.Body.RequestStateChange_OUTPUT.ReturnValue); rv != 0 {
		return &KVMError{Step: "KVMRedirectionSAP.RequestStateChange", ReturnValue: rv}
	}
	return nil
}

// UserConsent reads IPS_OptInService. With OptInRequired 0 or OptInState 3/4 it returns nil.
// Otherwise it starts opt-in when needed, asks the prompt and sends the six digit code.
func (d *Device) UserConsent(prompt ConsentPrompt) error {
	return d.userConsent(context.Background(), prompt, false)
}

// userConsent is UserConsent for KVM (allOnly false) or IDE-R and SOL (allOnly true), which need
// consent only when OptInRequired is All (0xFFFFFFFF), not when it is limited to KVM.
//
// A cancelled ctx stops it before StartOptIn, so no code appears on the host screen. When the
// cancel arrives after its own StartOptIn went out and the prompt then fails, it withdraws the
// request with CancelOptIn (best effort). A prompt error without a cancel leaves the opt-in
// running: the MCP server returns "code needed" and expects the code shown for the next call.
func (d *Device) userConsent(ctx context.Context, prompt ConsentPrompt, allOnly bool) error {
	svc, err := d.msgs.IPS.OptInService.Get()
	if err != nil {
		return fmt.Errorf("get opt-in service: %w", err)
	}
	cur := svc.Body.GetAndPutResponse
	if cur.Name == "" {
		return fmt.Errorf("get opt-in service: %w: IPS_OptInService", ErrIncompleteResponse)
	}
	if cur.OptInRequired == uint32(optin.OptInRequiredNone) ||
		(allOnly && cur.OptInRequired != uint32(optin.OptInRequiredAll)) ||
		cur.OptInState == int(optin.Received) || cur.OptInState == int(optin.InSession) {
		return nil
	}
	if prompt == nil {
		return ErrConsentRequired
	}
	started := false
	if cur.OptInState == int(optin.NotStarted) {
		if err := ctx.Err(); err != nil {
			return err
		}
		resp, err := d.msgs.IPS.OptInService.StartOptIn()
		if err != nil {
			return fmt.Errorf("start opt-in: %w", err)
		}
		if resp.Message == nil || !strings.Contains(resp.XMLOutput, "StartOptIn_OUTPUT") {
			return fmt.Errorf("start opt-in: %w: StartOptIn_OUTPUT", ErrIncompleteResponse)
		}
		if rv := resp.Body.StartOptInResponse.ReturnValue; rv != 0 {
			return &ConsentError{Step: "StartOptIn", ReturnValue: rv}
		}
		started = true
	}
	raw, err := prompt.ConsentCode()
	if err != nil {
		if started && ctx.Err() != nil {
			_, _ = d.msgs.IPS.OptInService.CancelOptIn() // best effort: the cancel is what counts
		}
		return fmt.Errorf("read consent code: %w", err)
	}
	code, err := parseConsentCode(raw)
	if err != nil {
		return err
	}
	resp, err := d.msgs.IPS.OptInService.SendOptInCode(code)
	if err != nil {
		return fmt.Errorf("send opt-in code: %w", err)
	}
	if resp.Message == nil || !strings.Contains(resp.XMLOutput, "SendOptInCode_OUTPUT") {
		return fmt.Errorf("send opt-in code: %w: SendOptInCode_OUTPUT", ErrIncompleteResponse)
	}
	if rv := resp.Body.SendOptInCodeResponse.ReturnValue; rv != 0 {
		return &ConsentError{Step: "SendOptInCode", ReturnValue: rv}
	}
	return nil
}

// parseConsentCode trims whitespace and requires exactly six ASCII digits.
func parseConsentCode(s string) (int, error) {
	s = strings.TrimSpace(s)
	if len(s) != 6 {
		return 0, ErrInvalidConsentCode
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, ErrInvalidConsentCode
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, ErrInvalidConsentCode
	}
	return n, nil
}

// OpenKVM runs EnableKVM, UserConsent and kvm.Dial on RedirectionAddress with the pinned TLS config
// and the AMT version of the last Status (session.Open reads it before any KVM connect).
func (d *Device) OpenKVM(ctx context.Context, quality kvm.Quality, prompt ConsentPrompt) (*kvm.Client, error) {
	if err := d.enableKVM(ctx); err != nil {
		return nil, err
	}
	if err := d.userConsent(ctx, prompt, false); err != nil {
		return nil, err
	}
	if d.cfg.UseTLS && d.tlsCfg == nil {
		// Without the pinned config kvm.Dial would connect in plain text.
		return nil, errors.New("kvm: TLS is enabled but the device has no pinned TLS config")
	}
	return kvm.Dial(ctx, kvm.Config{
		Addr:        d.cfg.RedirectionAddress(),
		Username:    d.cfg.Username,
		Password:    d.cfg.Password,
		Quality:     quality,
		AMTMajor:    int(d.amtMajor.Load()),
		TLS:         d.tlsCfg,
		DialContext: d.cfg.dialContext,
	})
}
