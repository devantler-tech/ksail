package hetzner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
)

const (
	firewallRulesLockOwner = "ksail.firewall-lock.owner"
	firewallLockWait       = 30 * time.Second
	firewallLockRetry      = time.Second
)

var (
	errFirewallLockBusy      = errors.New("another operation holds the firewall lock")
	errFirewallLockOwnership = errors.New("firewall lock is not owned by this operation")
	errFirewallLockRetained  = errors.New("rule update outcome is unknown, firewall lock retained")
)

const firewallLockNextStep = "if no other ksail process is changing this cluster's firewall and " +
	"its actions have finished, delete the lock in the Hetzner project and retry"

type firewallRulesLock struct {
	provider *Provider
	firewall *hcloud.Firewall
	owner    string
	retain   bool
}

// The provider enforces firewall-name uniqueness within a project. An unattached
// firewall reserves the same name for all clients of that project. Its name is
// independent of the client token or working directory.
func (p *Provider) lockFirewallRules(
	ctx context.Context,
	firewallName string,
) (*firewallRulesLock, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	ctx, cancel := context.WithTimeout(ctx, firewallLockWait)
	defer cancel()

	name := firewallRulesLockName(firewallName)
	owner := rand.Text()
	opts := hcloud.FirewallCreateOpts{
		Name: name,
		// The cluster label lets a cleanup of that cluster find a lock that an interrupted run left.
		Labels: map[string]string{
			firewallRulesLockOwner: owner,
			LabelClusterName:       strings.TrimSuffix(firewallName, FirewallSuffix),
		},
	}

	for {
		resource, err := p.reserveFirewallRules(ctx, opts, owner)
		if err == nil {
			return &firewallRulesLock{provider: p, firewall: resource, owner: owner}, nil
		}

		if !errors.Is(err, errFirewallLockBusy) {
			return nil, err
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf(
				"wait for firewall rules lock %s of cluster %q: %w: %w; %s",
				name, opts.Labels[LabelClusterName], err, ctx.Err(), firewallLockNextStep,
			)
		case <-time.After(firewallLockRetry):
		}
	}
}

// ErrFirewallLockBusy lets a competing operation retry within its wait deadline.
func (p *Provider) reserveFirewallRules(
	ctx context.Context,
	opts hcloud.FirewallCreateOpts,
	owner string,
) (*hcloud.Firewall, error) {
	result, _, err := p.client.Firewall.Create(ctx, opts)
	if err == nil {
		if !ownsFirewallRulesLock(result.Firewall, opts.Name, owner) {
			return nil, fmt.Errorf("%w: %s", errFirewallLockOwnership, opts.Name)
		}

		return result.Firewall, nil
	}

	if !hcloud.IsError(err, hcloud.ErrorCodeUniquenessError) {
		return p.recoverFirewallRulesReservation(ctx, opts.Name, owner, err)
	}

	existing, _, err := p.client.Firewall.GetByName(ctx, opts.Name)
	if err != nil {
		return nil, fmt.Errorf("read firewall rules lock %s: %w", opts.Name, err)
	}

	if existing == nil {
		return nil, errFirewallLockBusy
	}

	if !isFirewallRulesLock(existing, opts.Name) {
		return nil, fmt.Errorf("%w: %s", errFirewallLockOwnership, opts.Name)
	}

	if ownsFirewallRulesLock(existing, opts.Name, owner) {
		// A repeated provider request can report a conflict after its create succeeded.
		return existing, nil
	}

	return nil, fmt.Errorf("%w (ID %d)", errFirewallLockBusy, existing.ID)
}

// A provider can create the reservation before the response is lost. Read it
// back by name and adopt it only when it carries this attempt's owner label.
func (p *Provider) recoverFirewallRulesReservation(
	ctx context.Context,
	name, owner string,
	createErr error,
) (*hcloud.Firewall, error) {
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), firewallLockWait)
	defer cancel()

	resource, _, err := p.client.Firewall.GetByName(checkCtx, name)
	if err != nil || !ownsFirewallRulesLock(resource, name, owner) {
		return nil, fmt.Errorf("reserve firewall rules lock %s: %w", name, createErr)
	}

	if ctx.Err() != nil {
		lock := &firewallRulesLock{provider: p, firewall: resource, owner: owner}

		return nil, errors.Join(
			fmt.Errorf("reserve firewall rules lock %s: %w", name, createErr),
			lock.release(ctx),
		)
	}

	return resource, nil
}

func withFirewallRulesLock[T any](
	ctx context.Context,
	p *Provider,
	name string,
	mutate func(*firewallRulesLock) (T, error),
) (T, error) {
	lock, err := p.lockFirewallRules(ctx, name)
	if err != nil {
		var zero T

		return zero, err
	}

	result, err := mutate(lock)

	releaseErr := lock.release(ctx)
	if releaseErr != nil {
		err = errors.Join(err, releaseErr)
	}

	return result, err
}

func (p *Provider) mutateFirewallRules(
	ctx context.Context,
	name string,
	mutate func(*firewallRulesLock) error,
) error {
	_, err := withFirewallRulesLock(ctx, p, name, func(lock *firewallRulesLock) (struct{}, error) {
		return struct{}{}, mutate(lock)
	})

	return err
}

func isFirewallRulesLock(resource *hcloud.Firewall, name string) bool {
	return resource != nil && resource.ID > 0 && resource.Name == name &&
		resource.Labels[firewallRulesLockOwner] != "" &&
		len(resource.Rules) == 0 && len(resource.AppliedTo) == 0
}

func ownsFirewallRulesLock(resource *hcloud.Firewall, name, owner string) bool {
	return isFirewallRulesLock(resource, name) && resource.Labels[firewallRulesLockOwner] == owner
}

func (l *firewallRulesLock) release(ctx context.Context) error {
	if l.retain {
		return fmt.Errorf(
			"%w: %s of cluster %q (ID %d); %s",
			errFirewallLockRetained, l.firewall.Name, l.firewall.Labels[LabelClusterName],
			l.firewall.ID, firewallLockNextStep,
		)
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), firewallLockWait)
	defer cancel()

	err := l.delete(ctx)
	if err != nil {
		return fmt.Errorf(
			"release firewall rules lock %s (ID %d): %w",
			l.firewall.Name,
			l.firewall.ID,
			err,
		)
	}

	return nil
}

func (l *firewallRulesLock) delete(ctx context.Context) error {
	resource, _, err := l.provider.client.Firewall.GetByID(ctx, l.firewall.ID)
	switch {
	case err != nil:
		return fmt.Errorf("read firewall rules lock by ID: %w", err)
	case resource == nil:
		return nil
	case resource.ID != l.firewall.ID || !ownsFirewallRulesLock(resource, l.firewall.Name, l.owner):
		return errFirewallLockOwnership
	}

	_, err = l.provider.client.Firewall.Delete(ctx, resource)
	if err != nil && !hcloud.IsError(err, hcloud.ErrorCodeNotFound) {
		return fmt.Errorf("delete firewall rules lock: %w", err)
	}

	return nil
}

// An accepted write can outlive a disconnected client. Retain the reservation
// on an ambiguous response instead of letting another client start a write.
// A Locked response can describe an earlier action that is still in flight.
func (l *firewallRulesLock) recordWriteError(response *hcloud.Response, err error) {
	var apiErr hcloud.Error

	if response != nil && response.Response != nil &&
		response.StatusCode >= http.StatusBadRequest &&
		response.StatusCode <= http.StatusTooManyRequests &&
		response.StatusCode != http.StatusRequestTimeout &&
		response.StatusCode != http.StatusLocked &&
		errors.As(err, &apiErr) {
		return
	}

	l.retain = true
}

func (l *firewallRulesLock) waitForActions(ctx context.Context, actions []*hcloud.Action) error {
	var (
		failures error
		deadline time.Time
	)

	for _, action := range actions {
		if action == nil || action.ID <= 0 {
			l.retain = true
			failures = errors.Join(failures, errFirewallLockRetained)

			continue
		}

		err := l.provider.waitForAction(ctx, action)
		if err != nil && !isFailedAction(err, action) {
			if deadline.IsZero() {
				deadline = time.Now().Add(firewallLockWait)
			}

			err = l.finishInterruptedWait(ctx, action, deadline)
		}

		if err != nil {
			l.retain = l.retain || !isFailedAction(err, action)
			failures = errors.Join(failures, err)
		}
	}

	return failures
}

// finishInterruptedWait asks once more about an action whose wait ended without an outcome, for
// example because the caller was canceled. A known outcome lets the caller release the lock and
// compensate its own rule. All actions of one change share the deadline.
func (l *firewallRulesLock) finishInterruptedWait(
	ctx context.Context,
	action *hcloud.Action,
	deadline time.Time,
) error {
	waitCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()

	return l.provider.waitForAction(waitCtx, action)
}

func isFailedAction(err error, action *hcloud.Action) bool {
	var actionErr hcloud.ActionError

	return errors.As(err, &actionErr) && actionErr.Action() != nil &&
		actionErr.Action().ID == action.ID && actionErr.Action().Status == hcloud.ActionStatusError
}

// deleteRetainedFirewallLock removes the lock that an interrupted run left for a cluster that is
// being deleted, so that a new cluster with the same name does not meet it.
func (p *Provider) deleteRetainedFirewallLock(ctx context.Context, clusterName string) error {
	name := firewallRulesLockName(clusterName + FirewallSuffix)

	resource, _, err := p.client.Firewall.GetByName(ctx, name)
	if err != nil {
		return fmt.Errorf("read firewall rules lock %s: %w", name, err)
	}

	if !isFirewallRulesLock(resource, name) || resource.Labels[LabelClusterName] != clusterName {
		return nil
	}

	_, err = p.attemptFirewallDelete(ctx, resource)
	if err != nil {
		return fmt.Errorf("delete firewall rules lock %s (ID %d): %w", name, resource.ID, err)
	}

	return nil
}

func firewallRulesLockName(firewallName string) string {
	return fmt.Sprintf("ksail-firewall-lock-%x", sha256.Sum256([]byte(firewallName)))
}
