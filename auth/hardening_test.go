package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

type cancelFirstProvider struct {
	cancel func()
	calls  int
}

func (p *cancelFirstProvider) Get(context.Context, Kind, string, string) (*Credentials, error) {
	p.calls++
	p.cancel()
	return nil, svn.ErrAuthnCredsUnavailable
}

func (p *cancelFirstProvider) Save(context.Context, *Credentials) error {
	return svn.ErrAuthnCredsNotSaved
}

type countProvider struct{ calls int }

func (p *countProvider) Get(context.Context, Kind, string, string) (*Credentials, error) {
	p.calls++
	return &Credentials{Kind: Simple, Username: "alice", Password: "secret"}, nil
}

func (p *countProvider) Save(context.Context, *Credentials) error { return nil }

func TestNilContextSafetyAndProviderCancellation(t *testing.T) {
	t.Parallel()
	var nilCtx context.Context
	dir := t.TempDir()
	disk := NewDiskProvider(dir)

	// Public DiskProvider and Baton methods must accept nil ctx without panicking.
	creds := &Credentials{Kind: Simple, Realm: "<https://example.com:443> realm", Username: "alice", Password: "p1", MaySave: true}
	if err := disk.Save(nilCtx, creds); err != nil {
		t.Fatalf("disk.Save(nil) = %v", err)
	}
	// Overwriting an existing credential file must succeed atomically (including Windows).
	creds.Password = "p2"
	if err := disk.Save(nilCtx, creds); err != nil {
		t.Fatalf("disk.Save(overwrite) = %v", err)
	}
	got, err := disk.Get(nilCtx, Simple, creds.Realm, "")
	if err != nil || got.Password != "p2" {
		t.Fatalf("disk.Get(nil) = (%+v, %v), want password p2", got, err)
	}
	entries, err := disk.List(nilCtx)
	if err != nil || len(entries) != 1 {
		t.Fatalf("disk.List(nil) = (%+v, %v), want 1 entry", entries, err)
	}

	baton := &Baton{Providers: []Provider{disk}, StorePasswords: true, StorePlaintext: PlaintextAlways}
	if gotB, getErr := baton.GetCredentials(nilCtx, Simple, creds.Realm, ""); getErr != nil || gotB.Password != "p2" {
		t.Fatalf("baton.GetCredentials(nil) = (%+v, %v)", gotB, getErr)
	}
	baton.Accepted(nilCtx, creds)

	// Cancellation triggered during provider 1 must stop before calling provider 2.
	ctx, cancel := context.WithCancel(t.Context())
	p1 := &cancelFirstProvider{cancel: cancel}
	p2 := &countProvider{}
	cancelBaton := &Baton{Providers: []Provider{p1, p2}}
	if _, err = cancelBaton.GetCredentials(ctx, Simple, "r", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled provider chain = %v, want context.Canceled", err)
	}
	if p2.calls != 0 {
		t.Fatalf("second provider called %d times after context cancellation", p2.calls)
	}

	// Cancellation triggered by the sole/final provider must propagate without calling Prompt.
	singleCtx, singleCancel := context.WithCancel(t.Context())
	promptCalls := 0
	singleBaton := &Baton{
		Providers: []Provider{&cancelFirstProvider{cancel: singleCancel}},
		Prompt: Prompt{
			Simple: func(context.Context, string, string, bool) (*Credentials, error) {
				promptCalls++
				return &Credentials{Kind: Simple, Username: "u", Password: "p"}, nil
			},
		},
	}
	if _, err = singleBaton.GetCredentials(singleCtx, Simple, "r", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("single canceled provider = %v, want context.Canceled", err)
	}
	if promptCalls != 0 {
		t.Fatalf("prompt called %d times after final provider canceled context", promptCalls)
	}
}

type saveErrProvider struct {
	err    error
	cancel func()
}

func (p *saveErrProvider) Get(context.Context, Kind, string, string) (*Credentials, error) {
	return nil, svn.ErrAuthnCredsUnavailable
}

func (p *saveErrProvider) Save(context.Context, *Credentials) error {
	if p.cancel != nil {
		p.cancel()
	}
	return p.err
}

func TestSaveCredentialsPassesThroughContextErrors(t *testing.T) {
	t.Parallel()
	creds := &Credentials{Kind: Simple, Realm: "r", Username: "alice", Password: "secret"}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"canceled", context.Canceled},
		{"deadline_exceeded", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := &Baton{
				Providers:      []Provider{&saveErrProvider{err: tc.err}},
				StorePasswords: true,
				StorePlaintext: PlaintextAlways,
			}
			got := b.SaveCredentials(t.Context(), creds)
			if !errors.Is(got, tc.err) || errors.Unwrap(got) != nil {
				t.Fatalf("SaveCredentials = %v, want unwrapped %v", got, tc.err)
			}
		})
	}

	t.Run("final_provider_cancels_context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		b := &Baton{
			Providers:      []Provider{&saveErrProvider{err: svn.ErrAuthnCredsNotSaved, cancel: cancel}},
			StorePasswords: true,
			StorePlaintext: PlaintextAlways,
		}
		got := b.SaveCredentials(ctx, creds)
		if !errors.Is(got, context.Canceled) || errors.Unwrap(got) != nil {
			t.Fatalf("SaveCredentials = %v, want unwrapped context.Canceled", got)
		}
	})
}
