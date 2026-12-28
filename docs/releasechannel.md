# ReleaseChannel

The ReleaseChannel feature provides a GitOps-friendly way to manage and coordinate container image upgrades across multiple Unleash instances in your Kubernetes cluster. It offers centralized image management with built-in safety mechanisms that protect against accidental configuration overwrites.

## Overview

ReleaseChannels solve the operational challenge of keeping multiple Unleash instances up-to-date with the latest container images. Instead of manually updating each instance individually, you can:

- **Define target images centrally** through ReleaseChannel resources
- **Automatically roll out updates** to connected Unleash instances
- **Maintain user control** with manual override capabilities
- **Ensure operational safety** with kubectl apply protection
- **Monitor rollout progress** through comprehensive status reporting

## How It Works

### Architecture Overview

ReleaseChannels use a **pull-based coordination model** where Unleash instances actively pull their desired images from the ReleaseChannel status:

1. **ReleaseChannel Definition** - Centrally defines the target container image in `spec.image`
2. **Instance Discovery** - ReleaseChannel controller discovers Unleash instances that reference it by name
3. **Status Map Update** - Controller writes desired images to `status.instanceImages` map (one entry per instance)
4. **Unleash Pull** - Unleash controllers periodically poll (every 30s in production, 100ms in tests) and read their desired image from the map
5. **Deployment** - Unleash controller updates its own Deployment with the pulled image
6. **Status Reporting** - ReleaseChannel monitors instance readiness via their status fields

This pull-based architecture prevents race conditions and ensures clean separation of concerns.

### Image Resolution Priority

When an Unleash controller determines which container image to use, it follows this priority order:

1. **Manual Override** (`spec.customImage`) - Highest priority, skips ReleaseChannel entirely
2. **ReleaseChannel Pull** - Reads from `ReleaseChannel.status.instanceImages[instanceName]`
3. **ReleaseChannel Fallback** - Uses `ReleaseChannel.spec.image` if not yet in map
4. **Environment Variable** (`UNLEASH_IMAGE`) - Environment defaults
5. **Default Image** - Built-in fallback image

This priority system ensures users always have control while benefiting from automated management.

## Getting Started

### Understanding the Pull Model

Before creating your first ReleaseChannel, it's important to understand how the pull-based coordination works:

1. **No Direct Updates**: ReleaseChannel controller never directly modifies Unleash resources
2. **Status Map**: Desired images are written to `ReleaseChannel.status.instanceImages` map
3. **Periodic Polling**: Unleash controllers poll this map every 30 seconds
4. **Self-Service**: Each Unleash instance pulls its own image and updates itself
5. **Progress Tracking**: ReleaseChannel monitors `Unleash.status.resolvedReleaseChannelImage` to track progress

This architecture prevents race conditions and ensures clean separation of concerns.

### Step 1: Create a ReleaseChannel

Create a ReleaseChannel to define your target image:

```yaml
apiVersion: unleash.nais.io/v1
kind: ReleaseChannel
metadata:
  name: stable
  namespace: unleash-system
spec:
  image: "quay.io/unleash/unleash-server:6.3.0"
```

### Step 2: Connect Unleash Instances

Configure your Unleash instances to use the ReleaseChannel:

```yaml
apiVersion: unleash.nais.io/v1
kind: Unleash
metadata:
  name: my-unleash
  namespace: unleash-system
spec:
  releaseChannel:
    name: stable
  database:
    url: "postgres://unleash:unleash@postgres:5432/unleash"
```

### Step 3: Deploy and Verify

Apply both resources and verify the connection:

```bash
kubectl apply -f releasechannel.yaml
kubectl apply -f unleash.yaml

# Check ReleaseChannel status
kubectl get releasechannel stable

# Verify Unleash is using the correct image
kubectl describe unleash my-unleash
```

## Common Usage Patterns

### Coordinated Upgrades

Update multiple Unleash instances simultaneously by updating the ReleaseChannel:

```yaml
# Update the ReleaseChannel
apiVersion: unleash.nais.io/v1
kind: ReleaseChannel
metadata:
  name: stable
spec:
  image: "quay.io/unleash/unleash-server:6.4.0"  # New version
```

All connected Unleash instances will automatically update to the new image.

### Environment-Specific Channels

Use different ReleaseChannels for different environments:

```yaml
# Production channel - stable releases
apiVersion: unleash.nais.io/v1
kind: ReleaseChannel
metadata:
  name: production
spec:
  image: "quay.io/unleash/unleash-server:6.3.0"
---
# Staging channel - latest releases
apiVersion: unleash.nais.io/v1
kind: ReleaseChannel
metadata:
  name: staging
spec:
  image: "quay.io/unleash/unleash-server:6.4.0-beta.1"
```

### Manual Overrides

Temporarily override the ReleaseChannel image for specific instances:

```yaml
apiVersion: unleash.nais.io/v1
kind: Unleash
metadata:
  name: debug-unleash
spec:
  customImage: "my-registry/unleash:debug"  # Overrides ReleaseChannel
  releaseChannel:
    name: stable  # Still tracked for future updates
```

The manual override takes precedence, but the ReleaseChannel connection is preserved for when you remove the override.

### Break-glass roll-forward

Use `spec.breakGlassImage` only when waiting for canaries, batches, or health
gates causes more harm than deploying a known-good image immediately. The
controller assigns the image to every remaining instance in the first assignment
reconciliation. It continues to report readiness and health after assignment,
but it does not wait for one batch before assigning the next. Break glass also
ignores `maxUpgradeTime` while assignments are being made; it does not disable
readiness or configured health checks after assignment.

`breakGlassImage` must exactly match `spec.image`. This binds the override to one
image and prevents it from applying to a later release. Downgrade protection
remains active; add `allowDowngrade: true` only when the emergency target is
older than the image most instances run.

Before using break glass:

1. Confirm the target image exists and is signed.
2. Confirm required environment variables, secrets, service accounts, and
   network policies are present on every target instance.
3. Record the current image and `status.previousImage`.
4. Have another maintainer approve the command and monitor the rollout.

Assign a new image to the whole channel immediately:

```bash
namespace=bifrost-unleash
channel=stable-v7
image=europe-north1-docker.pkg.dev/nais-io/nais/images/nais-unleash:v7-7.5.1-example

kubectl patch releasechannel "$channel" -n "$namespace" --type=merge \
  -p "{\"spec\":{\"image\":\"$image\",\"breakGlassImage\":\"$image\"}}"
```

For an intentional downgrade, include the separate downgrade acknowledgement:

```bash
kubectl patch releasechannel "$channel" -n "$namespace" --type=merge \
  -p "{\"spec\":{\"image\":\"$image\",\"breakGlassImage\":\"$image\",\"allowDowngrade\":true}}"
```

Monitor assignments and availability until all instances report the target:

```bash
kubectl get releasechannel "$channel" -n "$namespace" -w
kubectl get unleash -n "$namespace" \
  -o custom-columns=NAME:.metadata.name,IMAGE:.status.resolvedReleaseChannelImage,READY:.status.reconciled,CONNECTED:.status.connected
```

Clear the override as soon as the fleet has recovered. Also restore
`allowDowngrade` if it was enabled:

```bash
kubectl patch releasechannel "$channel" -n "$namespace" --type=json \
  -p='[
    {"op":"remove","path":"/spec/breakGlassImage"},
    {"op":"replace","path":"/spec/allowDowngrade","value":false}
  ]'
```

If `allowDowngrade` was absent before the incident, omit the second operation.
Do not edit `status.instanceImages` directly. The controller owns that map and
will overwrite manual status changes.

## kubectl Apply Safety

One of the key benefits of ReleaseChannels is protection against accidental configuration loss during `kubectl apply` operations.

### The Problem

Without ReleaseChannels, if you accidentally run `kubectl apply` with incomplete YAML that omits the `customImage` field, your Unleash instance might revert to a default image, causing unexpected downgrades.

### The Solution

ReleaseChannels use Kubernetes status subresources to track the intended image separately from user-managed configuration:

```yaml
# User applies incomplete YAML (missing customImage)
apiVersion: unleash.nais.io/v1
kind: Unleash
metadata:
  name: my-unleash
spec:
  releaseChannel:
    name: stable
  # customImage accidentally omitted
```

**What happens:**

1. `customImage` gets cleared by kubectl apply
2. Status fields survive (status subresource protection)
3. System falls back to ReleaseChannel image from status
4. Service continues running with correct image
5. ReleaseChannel controller automatically repairs the configuration

### Verification

You can verify the safety mechanism by checking both spec and status:

```bash
kubectl get unleash my-unleash -o yaml
```

```yaml
spec:
  customImage: "quay.io/unleash/unleash-server:6.3.0"  # Managed by ReleaseChannel
  releaseChannel:
    name: "stable"
status:
  resolvedReleaseChannelImage: "quay.io/unleash/unleash-server:6.3.0"  # Safety backup
  releaseChannelName: "stable"  # Validation reference
```

## Monitoring and Status

### ReleaseChannel Status

Check the overall status of a ReleaseChannel:

```bash
kubectl get releasechannel stable -o yaml
```

```yaml
status:
  conditions:
  - type: Reconciled
    status: "True"
    reason: ReconcileSuccess
    message: ReleaseChannel reconciled successfully
  instances: 3
  instancesUpToDate: 3
  completed: true
  lastReconcileTime: "2025-08-05T10:30:00Z"
```

### Status Fields Explained

- **instances**: Total Unleash instances managed by this ReleaseChannel
- **instancesUpToDate**: Number of instances running the target image
- **canaryInstances**: Number of canary instances (if canary enabled)
- **canaryInstancesUpToDate**: Number of canary instances running the target image
- **completed**: Whether all instances are up-to-date (alias for `rollout`)
- **rollout**: Boolean flag indicating rollout completion - true when all instances are up to date
- **phase**: Current rollout phase (Idle, Validating, Canary, Rolling, Completed, Failed, RollingBack)
- **progress**: Rollout progress as percentage (0-100)
- **version**: Version reported by Unleash instances after successful health check (populated from the first up-to-date instance's `status.version` field)
- **startTime**: When the current rollout started
- **estimatedCompletion**: Estimated completion time (reserved for future use)
- **lastReconcileTime**: When the ReleaseChannel was last processed
- **lastImageChangeTime**: Timestamp when `spec.image` was last changed (detected when PreviousImage is updated)
- **instanceImages**: Map of instance names to their desired images (source of truth for pull-based coordination)
- **instanceImagesGeneration**: Incremented when instanceImages changes (allows Unleash controller to detect stale reads)
- **previousImage**: Previous image stored for rollback purposes
- **failureReason**: Reason for rollout failure (if failed)

### Condition Types

The ReleaseChannel reports its state via the `Reconciled` condition with the following reasons:

- **Ready**: All instances are up to date and running the target image
- **NoInstances**: No Unleash instances reference this ReleaseChannel
- **Progressing**: Rollout is in progress (shows count of updated instances)
- **RollingBack**: Rolling back to previous image due to failure
- **FailedRollout**: Rollout failed (check `failureReason` for details)

### Monitoring Commands

```bash
# Overview of all ReleaseChannels
kubectl get releasechannels

# Detailed status of a specific ReleaseChannel
kubectl describe releasechannel stable

# Check which Unleash instances are connected
kubectl get unleash -o custom-columns=NAME:.metadata.name,CHANNEL:.spec.releaseChannel.name,IMAGE:.spec.customImage

# Monitor rollout progress
kubectl get releasechannel stable -w
```

## Advanced Configuration

### Multiple ReleaseChannels

Organize your deployments with multiple channels:

```yaml
# Stable production releases
apiVersion: unleash.nais.io/v1
kind: ReleaseChannel
metadata:
  name: stable
spec:
  image: "quay.io/unleash/unleash-server:6.3.0"
---
# Beta testing releases
apiVersion: unleash.nais.io/v1
kind: ReleaseChannel
metadata:
  name: beta
spec:
  image: "quay.io/unleash/unleash-server:6.4.0-beta.1"
---
# Development releases
apiVersion: unleash.nais.io/v1
kind: ReleaseChannel
metadata:
  name: development
spec:
  image: "quay.io/unleash/unleash-server:main"
```

### Gradual Rollouts

Implement gradual rollouts by updating ReleaseChannels in stages:

1. **Update beta channel first**

```bash
kubectl patch releasechannel beta --type='merge' -p='{\"spec\":{\"image\":\"quay.io/unleash/unleash-server:6.4.0\"}}'
```

2. **Verify beta instances are healthy**

```bash
kubectl get unleash -l releaseChannel=beta
```

3. **Promote to stable channel**

```bash
kubectl patch releasechannel stable --type='merge' -p='{\"spec\":{\"image\":\"quay.io/unleash/unleash-server:6.4.0\"}}'
```

For changes that introduce a required dependency or credential, deploy
compatibility in separate releases:

1. Provision the new environment variables, secrets, and network policies while
   the old application still ignores them.
2. Verify those resources across the full fleet.
3. Roll out an application version that can use the new dependency.
4. Remove the old path only after every instance is healthy on the new version.

Never merge the provisioning and mandatory-consumer changes into a rollout that
can reach production in either order.

## Troubleshooting

### Common Issues

#### Instances Not Updating

**Symptoms:** ReleaseChannel updated but Unleash instances still running old image

**Solutions:**

1. Verify the ReleaseChannel name matches exactly:

   ```bash
   kubectl get unleash my-unleash -o jsonpath='{.spec.releaseChannel.name}'
   kubectl get releasechannel
   ```

2. Check if manual override is present:

   ```bash
   kubectl get unleash my-unleash -o jsonpath='{.spec.customImage}'
   ```

3. Verify namespace alignment:

   ```bash
   kubectl get releasechannel -n <namespace>
   kubectl get unleash -n <namespace>
   ```

#### Status Not Updating

**Symptoms:** Status fields show outdated information

**Solutions:**

1. Check controller logs:

   ```bash
   kubectl logs -n unleasherator-system deployment/unleasherator-controller-manager -c manager | grep releasechannel
   ```

2. Force reconciliation by adding a label:

   ```bash
   kubectl label releasechannel stable reconcile=$(date +%s)
   ```

#### Downgrade Refused

**Symptoms:** `spec.image` was changed but the phase returns to `Idle`, with a
`DowngradeRefused` condition and a warning event.

The controller compares the semantic version embedded in the image tag against
the version instances already run, and refuses to roll out an older one. A
yanked or mistyped tag is otherwise indistinguishable from an upgrade, and the
rollout would complete "successfully" onto the bad image.

The comparison is against the image **most instances run**, so a single instance
that has ended up ahead of the fleet does not block everyone else from upgrading.
Instances ahead of that image are moved back onto it, which is inherent in a
channel having one target.

Every phase that can move instances checks this, not just `Idle`. Editing
`spec.image` during a rollout stops it: any batch in flight is dropped so no
further instance is assigned the older target, and the channel returns to `Idle`.
Instances already moved stay where they are.

**Solutions:**

1. Confirm which version is being refused:

   ```bash
   kubectl get releasechannel stable -o jsonpath='{.status.conditions[?(@.reason=="DowngradeRefused")].message}'
   ```

2. If the older image is genuinely the intended target, allow it explicitly:

   ```bash
   kubectl patch releasechannel stable --type='merge' -p='{"spec":{"allowDowngrade":true}}'
   ```

   For reverting a bad rollout, prefer `spec.rollback` over `allowDowngrade`.

Tags with no recognisable version — `latest`, digest pins — cannot be ordered
and are never refused.

#### Rollout Failed on maxUpgradeTime

**Symptoms:** the rollout failed with `Rollout exceeded maxUpgradeTime`, naming a
limit nobody configured.

When `spec.strategy.maxUpgradeTime` is unset the budget is derived from the work
the rollout actually has to do: `ceil(instances / maxParallel)` batches, each
allowed `healthChecks.initialDelay + healthChecks.timeout + strategy.batchInterval`
(6 minutes on the defaults). The controller adds 30 seconds per batch and one
final 30-second allowance for reconciliation and completion observation. A
three-instance rollout with `maxParallel: 1` therefore gets 20 minutes rather
than failing at the exact 18-minute batch boundary.

The derivation is floored at 10 minutes so small fleets never get less budget than
before, and capped at 2 hours so a wedged rollout is still caught rather than
hanging for most of a day. The failure message spells out the arithmetic.

`maxUpgradeTime` used to carry a CRD default of `10m`. Removing that default does
not strip the value from channels that already stored it, and a defaulted field
is owned by no field manager so no apply prunes it either. A stored `10m` is
therefore indistinguishable from a channel that never chose a limit, and is
treated as unset. Any other value is a deliberate choice and is used exactly as
given. The derivation is floored at `10m`, so this can only ever grant more time
than the stored value, never less.

Running out of budget does not necessarily strand a rollout. If the attempt moved
instances onto the target image, the rollout is slow rather than wedged: the
channel returns to `Idle` and starts again, resuming from whatever already
migrated, with `status.resumeProgress` recording how far it had got. An attempt
that advances no instance at all stops. Channels with `spec.rollback.enabled` and
a known baseline roll back on a timeout instead, which is what that setting asks
for.

Increasing `spec.strategy.maxUpgradeTime` beyond the elapsed rollout time also
restarts a channel that already stopped in `Failed`. This makes the override
named in the failure message an effective recovery action.

**Solutions:**

1. See what the rollout was given and why:

   ```bash
   kubectl get releasechannel stable -o jsonpath='{.status.failureReason}'
   ```

2. Raise `maxParallel` to reduce the number of batches and rollout duration:

   ```bash
   kubectl patch releasechannel stable --type='merge' -p='{"spec":{"strategy":{"maxParallel":5}}}'
   ```

3. Or pin an exact ceiling, which is used as given and never derived:

   ```bash
   kubectl patch releasechannel stable --type='merge' -p='{"spec":{"strategy":{"maxUpgradeTime":"3h"}}}'
   ```

For managed tenants, set the matching per-version `maxUpgradeTime` Fasit value
instead of patching the resource directly. Fasit preserves the override across
chart reconciliations and provides the audit trail. Clear the value after the
rollout completes to return to the derived default.

#### Rollout Cannot Be Rolled Back

**Symptoms:** a failed rollout sits in `Failed` with a `RollbackUnavailable`
condition even though `spec.rollback.enabled` is true.

No rollback baseline was captured — either nothing was deployed before this
rollout, or instances disagreed about what they were running and the controller
refused to pick one of several images to send everyone back to. The condition
message keeps the original failure reason so the actual cause is not lost.

The controller will not retry on its own, but either edit below is picked up
immediately through the channel's own watch.

**Solutions:**

1. Roll back explicitly, if you know the good image. The channel moves to
   `RollingBack` on the next reconcile:

   ```bash
   kubectl patch releasechannel stable --type='merge' -p='{"spec":{"rollback":{"previousImage":"quay.io/unleash/unleash-server:6.3.0"}}}'
   ```

2. Or point `spec.image` somewhere else and let the rollout go forward instead.
   Changing it to any image other than the one that failed returns the channel to
   `Idle` and starts a fresh rollout, resuming from whatever already migrated:

   ```bash
   kubectl patch releasechannel stable --type='merge' -p='{"spec":{"image":"quay.io/unleash/unleash-server:6.4.1"}}'
   ```

   `status.failedImage` records which image the failure was on.

#### Rollout Stuck

**Symptoms:** ReleaseChannel shows partial completion

**Solutions:**

1. Check individual Unleash instance status:

   ```bash
   kubectl describe unleash <instance-name>
   ```

2. Look for resource conflicts:

   ```bash
   kubectl get events --field-selector involvedObject.kind=Unleash
   ```

### Debugging Commands

```bash
# Check ReleaseChannel controller logs
kubectl logs -n unleasherator-system -l app.kubernetes.io/name=unleasherator -c manager | grep releasechannel

# Check Unleash controller logs
kubectl logs -n unleasherator-system -l app.kubernetes.io/name=unleasherator -c manager | grep unleash

# View recent events
kubectl get events --sort-by='.lastTimestamp' | grep -E '(ReleaseChannel|Unleash)'

# Check resource conflicts
kubectl get events --field-selector reason=FailedUpdate
```

## Best Practices

### Naming Conventions

Use descriptive, environment-specific names:

- `production` or `prod` - Stable production releases
- `staging` or `stage` - Pre-production testing
- `development` or `dev` - Latest development builds
- `beta` - Beta testing releases
- `canary` - Canary deployment testing

### Image Management

1. **Use semantic versioning** in your images: `6.3.0`, `6.4.0-beta.1`
2. **Avoid `latest` tags** for production ReleaseChannels
3. **Test in lower environments** before promoting to production
4. **Keep a rollback plan** by maintaining previous ReleaseChannel definitions
5. **Expect downgrades to be refused** — set `spec.allowDowngrade: true` only when an older image really is the intended target

### Operational Guidelines

1. **Monitor rollouts** using status fields and events
2. **Use gradual promotion** through multiple ReleaseChannels
3. **Maintain documentation** of your ReleaseChannel strategy
4. **Implement GitOps workflows** for ReleaseChannel management
5. **Test kubectl apply scenarios** in development environments

### Security Considerations

1. **Use private registries** for production images
2. **Implement image scanning** in your CI/CD pipeline
3. **Use signed images** where possible
4. **Restrict ReleaseChannel permissions** via RBAC
5. **Audit ReleaseChannel changes** through Git history

## Integration with GitOps

ReleaseChannels work excellently with GitOps workflows:

### Repository Structure

```
k8s/
├── base/
│   ├── releasechannel-stable.yaml
│   ├── releasechannel-beta.yaml
│   └── unleash-instances.yaml
├── environments/
│   ├── production/
│   │   └── kustomization.yaml
│   └── staging/
│       └── kustomization.yaml
```

### Automated Updates

Use tools like Renovate or Dependabot to automatically update ReleaseChannel images:

```yaml
# .github/renovate.json
{
  "kubernetes": {
    "fileMatch": ["k8s/.*\.yaml$"],
    "ignorePaths": ["k8s/environments/"]
  }
}
```

## Migration Guide

### From Manual Image Management

If you're currently managing Unleash images manually:

1. **Create ReleaseChannels** for your current image versions
2. **Update Unleash instances** to reference ReleaseChannels
3. **Verify connectivity** and status reporting
4. **Remove manual `customImage` fields** (optional)
5. **Update operational procedures** to use ReleaseChannels

### Rollback Procedure

If you need to rollback ReleaseChannel adoption:

1. **Set manual overrides** on all affected Unleash instances
2. **Remove ReleaseChannel references** from Unleash specs
3. **Delete ReleaseChannel resources** if no longer needed

The status subresource design ensures this process is safe and non-disruptive.

## Conclusion

ReleaseChannels provide a robust, safe, and user-friendly way to manage Unleash container images across your Kubernetes infrastructure. The combination of centralized management, kubectl apply safety, and flexible override capabilities makes them ideal for production environments where both automation and operational control are essential.

By leveraging ReleaseChannels, you can:

- Reduce operational overhead of image management
- Minimize risk of configuration errors
- Implement consistent deployment patterns
- Maintain full control when manual intervention is needed
- Scale your Unleash deployments with confidence

## Architecture

### Pull-Based Coordination Model

```mermaid
graph TD
    A[ReleaseChannel CRD] -->|spec.image| B[RC Controller]
    B -->|Discovers instances| C{Find Unleash<br/>with releaseChannel.name}
    C -->|Found| D[Update status.instanceImages map]
    D -->|Image per instance| E[ReleaseChannel Status]

    F[Unleash Controller] -->|Every 30s| G{Pull image from RC?}
    G -->|Yes: releaseChannel set| H[Read instanceImages map]
    H -->|Get desiredImage| I[Compare with current]
    I -->|Different| J[Update Deployment]
    I -->|Same| K[No action]

    J -->|Wait for ready| L[Update Unleash status]
    L -->|resolvedReleaseChannelImage| M[RC monitors readiness]
    M -->|Check status| N{All instances ready?}
    N -->|Yes| O[Phase: Completed]
    N -->|No| P[Continue monitoring]

    G -->|No: customImage set| Q[Use customImage]

    style E fill:#e1f5ff
    style H fill:#e1f5ff
    style D fill:#ffe1e1
    style M fill:#ffe1e1
```

### Phase State Machine

```mermaid
stateDiagram-v2
    [*] --> Idle
    Idle --> Validating: Image changed
    Validating --> Canary: Canary enabled
    Validating --> Rolling: No canary
    Validating --> Failed: Validation error
    Canary --> Rolling: Canaries healthy
    Canary --> Failed: Canary failed
    Canary --> RollingBack: Rollback triggered
    Rolling --> Completed: All instances ready
    Rolling --> Failed: Deployment failed
    Rolling --> RollingBack: Rollback triggered
    RollingBack --> Failed: Rollback failed
    RollingBack --> Idle: Rollback complete
    Completed --> Idle: New image
    Failed --> Idle: Retry/New image
```

### Key Components

**ReleaseChannel Controller:**
- Discovers Unleash instances via `spec.releaseChannel.name` reference
- Writes desired images to `status.instanceImages` map (one entry per instance name)
- Monitors instance `status.resolvedReleaseChannelImage` to track rollout progress
- Implements deployment strategies (canary, rolling)
- Records metrics for observability

**Unleash Controller:**
- Polls every 30s (production) / 100ms (tests) via `ResolveReleaseChannelImage()`
- Reads from `ReleaseChannel.status.instanceImages[instanceName]`
- Updates own Deployment with pulled image
- Reports back via `status.resolvedReleaseChannelImage`
- Respects `spec.customImage` override (highest priority)

**Benefits:**
- No bidirectional status writes (prevents race conditions)
- Clear ownership: RC owns desired state, Unleash owns current state
- Periodic polling ensures eventual consistency
- Manual overrides (`customImage`) are respected

## Key Features

### 1. **Automatic Instance Discovery**

- Finds Unleash instances that reference the ReleaseChannel by name
- Uses `IsCandidate()` method to determine eligibility
- Works within namespace boundaries

### 2. **Intelligent Update Logic**

- Only updates instances that need it via `ShouldUpdate()` method
- Compares current `CustomImage` with ReleaseChannel target image
- Skips instances already running the target version

### 3. **Conflict Resolution**

- Implements retry logic with exponential backoff
- Handles Kubernetes optimistic concurrency control conflicts
- Up to 3 retry attempts with increasing delays

### 4. **Phase-Based Management**

- **Idle**: No active rollout, waiting for changes
- **Validating**: Validating configuration and discovering instances
- **Canary**: Deploying to canary instances first (if enabled)
- **Rolling**: Rolling out to remaining instances
- **Completed**: All instances updated successfully
- **Failed**: Rollout encountered errors
- **RollingBack**: Automatic rollback in progress (if enabled)

### 5. **Rich Status Reporting**

- Total instances managed
- Instances up-to-date
- Progress percentage
- Last reconciliation time
- Kubernetes conditions for detailed status

## Implementation Status

### ✅ Fully Implemented Features

The following features are production-ready and fully tested:

**Core Functionality:**
- ✅ Pull-based image coordination via `status.instanceImages` map
- ✅ Periodic polling by Unleash controllers (30s production, 100ms tests)
- ✅ Manual override support (`spec.customImage` takes precedence)
- ✅ Instance discovery and filtering
- ✅ Phase-based rollout state machine (Idle → Canary → Rolling → Completed)
- ✅ Conflict resolution with retry logic

**Deployment Strategies:**
- ✅ Sequential deployment (`maxParallel: 1`, default)
- ✅ Parallel deployment with configurable `maxParallel`
- ✅ Canary deployment with label selectors
- ✅ Batch interval controls for staged rollouts

**Health & Safety:**
- ✅ Health checks after deployment with configurable delays/timeouts
- ✅ Custom health check endpoint support (`spec.healthChecks.endpoint`)
- ✅ Deployment readiness monitoring
- ✅ Graceful handling of missing ReleaseChannels
- ✅ Status reporting and progress tracking
- ✅ `maxUpgradeTime` enforcement - fails rollout if exceeded (derived from batch count when unset, see below)
- ✅ Automatic rollback on failure (`spec.rollback.enabled` + `spec.rollback.onFailure`)

**Observability:**
- ✅ Comprehensive Prometheus metrics (status, rollouts, duration, health checks, phase transitions)
- ✅ Rich status reporting (instances, instancesUpToDate, phase, conditions)
- ✅ Event recording for audit trail

**Testing:**
- ✅ 6 comprehensive test scenarios
- ✅ HTTP mock isolation for reliable tests
- ✅ Canary deployment validation
- ✅ Multiple instance coordination tests

### 🚧 Planned Features

Features defined in the CRD but not yet implemented:

- ⏳ Progressive delivery percentages
- ⏳ Integration with external monitoring systems
- ⏳ Cross-namespace ReleaseChannel support

## Configuration

### Basic ReleaseChannel

```yaml
apiVersion: unleash.nais.io/v1
kind: ReleaseChannel
metadata:
  name: unleash-stable
  namespace: unleash-system
spec:
  image: "unleashorg/unleash-server:5.7.0"
```

### Advanced ReleaseChannel with Canary

```yaml
apiVersion: unleash.nais.io/v1
kind: ReleaseChannel
metadata:
  name: unleash-beta
  namespace: unleash-system
spec:
  image: "unleashorg/unleash-server:5.8.0-beta.1"
  strategy:
    maxParallel: 3
    canary:
      enabled: true
      podSelector:
        matchLabels:
          deployment: "canary"
```

### Unleash Instance Configuration

```yaml
apiVersion: unleash.nais.io/v1
kind: Unleash
metadata:
  name: unleash-production
  namespace: unleash-system
  labels:
    deployment: "production"
spec:
  database:
    url: "postgres://unleash-db:5432/unleash"
  # Connect to ReleaseChannel
  releaseChannel:
    name: unleash-stable
```

## Status Monitoring

The ReleaseChannel provides comprehensive status information:

```yaml
status:
  conditions:
  - type: Reconciled
    status: "True"
    reason: Ready
    message: All 5 instances are up to date
  instances: 5
  instancesUpToDate: 5
  canaryInstances: 2
  canaryInstancesUpToDate: 2
  completed: true
  rollout: true
  version: "6.3.0"
  lastReconcileTime: "2025-08-05T10:30:00Z"
  lastImageChangeTime: "2025-08-05T10:00:00Z"
  previousImage: "quay.io/unleash/unleash-server:6.2.0"
```

### Status Fields

- **instances**: Total number of Unleash instances managed by this ReleaseChannel
- **instancesUpToDate**: Number of instances running the target image
- **canaryInstances**: Number of instances identified as canary instances
- **canaryInstancesUpToDate**: Number of canary instances running the target image
- **completed**: Boolean indicating if all instances are up-to-date (alias for `rollout`)
- **rollout**: Boolean flag indicating rollout completion
- **version**: Version reported by Unleash instances (from first up-to-date instance)
- **lastReconcileTime**: Timestamp of last reconciliation
- **lastImageChangeTime**: Timestamp when spec.image was last changed
- **previousImage**: Previous image for rollback purposes

### kubectl Commands

Monitor ReleaseChannel status:

```bash
kubectl get releasechannels
kubectl describe releasechannel unleash-stable
```

View detailed status:

```bash
kubectl get releasechannel unleash-stable -o yaml
```

## Deployment Strategies

### 1. Sequential Deployment (Default)

```yaml
spec:
  strategy:
    maxParallel: 1  # Default
```

### 2. Parallel Deployment

```yaml
spec:
  strategy:
    maxParallel: 5  # Deploy to 5 instances simultaneously
```

### 3. Canary-First Deployment

```yaml
spec:
  strategy:
    maxParallel: 2
    canary:
      enabled: true
      podSelector:
        matchLabels:
          tier: "canary"
```

## Integration Points

### 1. **Unleash Controller Integration**

- ReleaseChannel updates `CustomImage` field
- Unleash controller handles the actual deployment
- Waits for Unleash instance to become ready

### 2. **RBAC Permissions**

- Read/write ReleaseChannel resources
- Read/write Unleash resources
- Update status subresources

### 3. **Event Recording**

- Success/failure events for each instance update
- Canary-specific events
- Integration with Kubernetes event system

## Troubleshooting

### Common Issues

1. **Instances not updating**
   - Check if `releaseChannel.name` matches in Unleash spec
   - Verify namespace alignment
   - Check RBAC permissions

2. **Canary deployment not working**
   - Verify label selector matches canary instance labels
   - Ensure `canary.enabled: true`
   - Check instance labeling

3. **Slow rollouts**
   - Increase `maxParallel` for faster deployments
   - Check individual Unleash instance readiness
   - Monitor resource constraints

### Debugging Commands

```bash
# Check ReleaseChannel logs
kubectl logs -l app.kubernetes.io/name=unleasherator -c manager

# Check events
kubectl get events --field-selector involvedObject.kind=ReleaseChannel

# Check Unleash instance status
kubectl get unleash -o wide
```

## Monitoring and Metrics

The ReleaseChannel controller exposes comprehensive Prometheus metrics for monitoring rollout performance, success rates, and operational health. These metrics help you:

- Track rollout success and failure rates
- Monitor rollout duration and performance
- Identify instances that are out of sync
- Alert on problematic conditions
- Understand ReleaseChannel adoption and usage patterns

### Available Metrics

The following metrics are **currently implemented** and exposed:

#### Core Status Metrics

- **`unleasherator_releasechannel_status`** (Gauge)
  Current status of ReleaseChannels (1=completed, 0.5=in-progress, 0=failed)
  Labels: `namespace`, `name`

- **`unleasherator_releasechannel_instances_total`** (Gauge)
  Total number of Unleash instances managed by each ReleaseChannel
  Labels: `namespace`, `name`

- **`unleasherator_releasechannel_instances_up_to_date`** (Gauge)
  Number of instances currently running the target image
  Labels: `namespace`, `name`

#### Rollout Performance Metrics

- **`unleasherator_releasechannel_rollouts_total`** (Counter)
  Total number of rollout events (success/failed)
  Labels: `namespace`, `name`, `result` (`success`|`failed`)

- **`unleasherator_releasechannel_rollout_duration_seconds`** (Histogram)
  Duration of complete rollouts from start to finish
  Buckets: Exponential from 1s to ~17 minutes
  Labels: `namespace`, `name`

#### Health Check Metrics

- **`unleasherator_releasechannel_health_checks_total`** (Counter)
  Health check results during deployments
  Labels: `namespace`, `name`, `result` (`success`|`failed`)

#### Operational Metrics

- **`unleasherator_releasechannel_phase_transitions_total`** (Counter)
  Phase transitions for tracking rollout progression
  Labels: `namespace`, `name`, `phase`

### Quick Monitoring Queries

Here are useful Prometheus queries for monitoring ReleaseChannels:

```promql
# Instances out of sync (need updating)
unleasherator_releasechannel_instances_total - unleasherator_releasechannel_instances_up_to_date > 0

# Rollout success rate (last 24h)
sum(rate(unleasherator_releasechannel_rollouts_total{result="success"}[24h]))
/
sum(rate(unleasherator_releasechannel_rollouts_total[24h]))
* 100

# Average rollout duration (last 5m)
rate(unleasherator_releasechannel_rollout_duration_seconds_sum[5m])
/
rate(unleasherator_releasechannel_rollout_duration_seconds_count[5m])

# Failed rollouts
sum(rate(unleasherator_releasechannel_rollouts_total{result="failed"}[1h])) by (exported_namespace, name)

# Health check failure rate
sum(rate(unleasherator_releasechannel_health_checks_total{result="failed"}[5m])) by (exported_namespace, name)
/
sum(rate(unleasherator_releasechannel_health_checks_total[5m])) by (exported_namespace, name)

# ReleaseChannels currently in progress (not idle/completed)
unleasherator_releasechannel_status == 0.5

# Phase transition rate (useful for debugging stuck rollouts)
rate(unleasherator_releasechannel_phase_transitions_total[5m])
```

### Alerting Examples

Consider setting up alerts for these conditions:

```yaml
groups:
- name: releasechannel_alerts
  rules:
  # Alert when rollout has high failure rate
  - alert: ReleaseChannelHighFailureRate
    expr: |
      sum(rate(unleasherator_releasechannel_rollouts_total{result="failed"}[1h])) by (exported_namespace, name)
      /
      sum(rate(unleasherator_releasechannel_rollouts_total[1h])) by (exported_namespace, name)
      > 0.1
    for: 5m
    annotations:
      summary: "ReleaseChannel {{ $labels.exported_namespace }}/{{ $labels.name }} has >10% rollout failure rate"
      description: "{{ $value | humanizePercentage }} of rollouts failed in the last hour"

  # Alert when instances stuck out of sync
  - alert: ReleaseChannelInstancesOutOfSync
    expr: |
      (unleasherator_releasechannel_instances_total -
       unleasherator_releasechannel_instances_up_to_date) > 0
    for: 30m
    annotations:
      summary: "ReleaseChannel {{ $labels.exported_namespace }}/{{ $labels.name }} has instances out of sync for 30m"
      description: "{{ $value }} instance(s) have not updated to target image"

  # Alert on slow rollouts
  - alert: ReleaseChannelSlowRollout
    expr: |
      histogram_quantile(0.95,
        rate(unleasherator_releasechannel_rollout_duration_seconds_bucket[5m])
      ) > 300
    for: 10m
    annotations:
      summary: "ReleaseChannel {{ $labels.exported_namespace }}/{{ $labels.name }} rollouts are slow"
      description: "95th percentile rollout duration is {{ $value | humanizeDuration }}"

  # Alert when ReleaseChannel is stuck in a phase
  - alert: ReleaseChannelStuckInProgress
    expr: unleasherator_releasechannel_status == 0.5
    for: 1h
    annotations:
      summary: "ReleaseChannel {{ $labels.exported_namespace }}/{{ $labels.name }} stuck in progress"
      description: "ReleaseChannel has been in a non-final state for over 1 hour"

  # Alert on health check failures
  - alert: ReleaseChannelHealthChecksFailing
    expr: |
      sum(rate(unleasherator_releasechannel_health_checks_total{result="failed"}[15m])) by (exported_namespace, name)
      > 0
    for: 5m
    annotations:
      summary: "ReleaseChannel {{ $labels.exported_namespace }}/{{ $labels.name }} health checks failing"
      description: "Health checks have failed during deployment"
```

For comprehensive observability guidance, monitoring setup, and advanced troubleshooting techniques for the entire Unleasherator controller, see the [Observability Guide](observability.md).

## Best Practices

1. **Use descriptive names** for ReleaseChannels (e.g., `unleash-stable`, `unleash-canary`)

2. **Start with canary deployments** for production environments

3. **Monitor rollout progress** using status fields and events

4. **Use appropriate `maxParallel`** settings based on cluster capacity

5. **Test ReleaseChannels** in development environments first

6. **Use GitOps workflows** to manage ReleaseChannel definitions

7. **Set up monitoring and alerts** using the provided Prometheus metrics

8. **Monitor resource conflicts** to identify optimization opportunities

## Future Enhancements

Potential improvements could include:

- **Advanced strategies**: Blue/green deployments, percentage-based rollouts
- **Cross-namespace support**: Manage instances across multiple namespaces
- **Integration hooks**: Webhooks for external notifications
- **External monitoring integration**: Integration with PagerDuty, Slack, etc.

## Security Considerations

- ReleaseChannels operate within namespace boundaries
- RBAC controls access to ReleaseChannel operations
- Image validation should be handled by admission controllers
- Consider using signed images for production deployments
