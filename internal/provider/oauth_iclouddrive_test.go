package provider

import (
	"context"
	"errors"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
)

func TestICloudDriveAuthSessionPush2FA(t *testing.T) {
	previous := icloudDriveConfigFn
	t.Cleanup(func() { icloudDriveConfigFn = previous })

	icloudDriveConfigFn = func(_ context.Context, _ string, m configmap.Mapper, in fs.ConfigIn) (*fs.ConfigOut, error) {
		switch in.State {
		case "":
			m.Set("cookies", "first-cookie")
			return fs.ConfigInput("2fa_do", "config_2fa", "Enter the 2FA code")
		case "2fa_do":
			if in.Result != "123456" {
				return nil, errors.New("unexpected code")
			}
			m.Set("trust_token", "trust-token-1")
			m.Set("cookies", "cookie-1")
			return nil, nil
		default:
			return nil, errors.New("unexpected state " + in.State)
		}
	}

	session, err := NewICloudDriveAuthSession(ICloudDriveAuthOptions{AppleID: "user@example.com", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	step, err := session.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if step.Done || step.State != "2fa_do" || step.Prompt != "Enter the 2FA code" {
		t.Fatalf("unexpected first step: %+v", step)
	}
	step, err = session.Continue(context.Background(), "123456")
	if err != nil {
		t.Fatal(err)
	}
	if !step.Done || step.TrustToken != "trust-token-1" || step.Cookies != "cookie-1" {
		t.Fatalf("unexpected completed step: %+v", step)
	}
}

func TestICloudDriveAuthSessionSMSChoice(t *testing.T) {
	previous := icloudDriveConfigFn
	t.Cleanup(func() { icloudDriveConfigFn = previous })

	icloudDriveConfigFn = func(_ context.Context, _ string, m configmap.Mapper, in fs.ConfigIn) (*fs.ConfigOut, error) {
		switch in.State {
		case "":
			return fs.ConfigChooseExclusiveFixed(
				"2fa_sms_select",
				"config_2fa_phone",
				"Select phone",
				[]fs.OptionExample{
					{Value: "1_sms", Help: "+1 555"},
					{Value: "2_sms", Help: "+1 666"},
				},
			)
		case "2fa_sms_select":
			if in.Result != "2_sms" {
				return nil, errors.New("unexpected selection")
			}
			m.Set("trust_token", "trust-token-2")
			m.Set("cookies", "cookie-2")
			return nil, nil
		default:
			return nil, errors.New("unexpected state " + in.State)
		}
	}

	session, err := NewICloudDriveAuthSession(ICloudDriveAuthOptions{AppleID: "user@example.com", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	step, err := session.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if step.Done || step.State != "2fa_sms_select" || len(step.Options) != 2 {
		t.Fatalf("unexpected SMS selection step: %+v", step)
	}
	step, err = session.Continue(context.Background(), "2_sms")
	if err != nil {
		t.Fatal(err)
	}
	if !step.Done || step.TrustToken != "trust-token-2" || step.Cookies != "cookie-2" {
		t.Fatalf("unexpected completed step: %+v", step)
	}
}
