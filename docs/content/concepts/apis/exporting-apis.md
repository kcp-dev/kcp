# Exporting and Binding APIs

If you're looking to provide APIs that can be consumed by multiple workspaces, this section is for you!

kcp adds new APIs that enable this new model of publishing and consuming APIs. The following diagram shows a workspace
that an API provider would use to export their `widgets` API. The provider uses kcp's new `APIResourceSchema` type to
define the schema for `widgets`, and the new `APIExport` type to export `widgets` to other workspaces.

2 separate consumer workspaces use kcp's new `APIBinding` type to add the `widgets` API to their workspaces. They can
then proceed to CRUD `widgets` in their workspaces, just like any other API type (e.g. `namespaces`, `configmaps`,
etc.).

```mermaid
flowchart TD
    subgraph provider["API Provider Workspace"]
        export["Widgets APIExport"]
        schema["Widgets APIResourceSchema"]
        export --> schema
    end

    subgraph consumer1["Consumer Workspace"]
        binding1["Widgets APIBinding"]
        widgetsA1["Widget A"]
        widgetsB1["Widget B"]
        widgetsC1["Widget C"]
        binding1 --> widgetsA1
        binding1 --> widgetsB1
        binding1 --> widgetsC1
    end

    subgraph consumer2["Consumer Workspace"]
        binding2["Widgets APIBinding"]
        widgetsA2["Widget A"]
        widgetsB2["Widget B"]
        widgetsC2["Widget C"]
        binding2 --> widgetsA2
        binding2 --> widgetsB2
        binding2 --> widgetsC2
    end

    export --> binding1
    export --> binding2

    classDef state color:#F77
    classDef or fill:none,stroke:none
    class export,schema,binding1,binding2 resource;
```

**Diagram: 1 APIExport consumed by 2 different workspaces** ([source][diagram1])

Above we talked about needing 1 controller instance per workspace, as workspace is roughly synonymous with cluster, and
most/all controllers out there currently only support a single cluster. But because multiple workspaces coexist in kcp,
we can be much more efficient and have 1 controller handle `widgets` in multiple workspaces!

We achieve this using a specific URL just for your controller for your `APIExport`.

You'll need to do a few things:

1. Define 1 or more `APIResourceSchema` objects, 1 per API resource (just like you'd do with CRDs).
2. Define an `APIExport` object that references all the `APIResourceSchema` instances you want to export.
3. Write controllers that are multi-workspace aware.

Let's look at each of these in more detail.

## Define APIResourceSchemas

An `APIResourceSchema` defines a single custom API type. It is almost identical to a CRD, but creating
an `APIResourceSchema` instance does not add a usable API to the server. By intentionally decoupling the schema
definition from serving, API owners can be more explicit about API evolution. In the future, we could envision the
possibility of a new `APIDeployment` resource that coordinates rolling out API updates.

Here is an example for a `widgets` resource:

```yaml
apiVersion: apis.kcp.io/v1alpha1
kind: APIResourceSchema
metadata:
  name: v220801.widgets.example.kcp.io # (1)
spec:
  group: example.kcp.io
  names:
    categories:
    - kcp
    kind: Widget
    listKind: WidgetList
    plural: widgets
    singular: widget
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - description: The current phase
      jsonPath: .status.phase
      name: Phase
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1alpha1
    schema:
      description: 'NOTE: full schema omitted for brevity'
      type: object
    served: true
    storage: true
    subresources:
      status: {}
```

1. `name` must be of the format `<some prefix>.<plural resource name>.<group name>`. For this example:
       - `<some prefix>` is `v220801`
       - `<plural resource name>` is `widgets`
       - `<group name>` is `example.kcp.io`

An `APIResourceSchema`'s `spec` is immutable; if you need to make changes to your API schema, you create a new instance.

Once you've created at least one `APIResourceSchema`, you can proceed with creating your `APIExport`.

## Define Your APIExport

An `APIExport` is the way an API provider makes one or more APIs (coming from `APIResourceSchemas`) available to
workspaces.

Here is an example `APIExport` called `example.kcp.io` that exports 1 resource: `widgets`.

```yaml
apiVersion: apis.kcp.io/v1alpha2
kind: APIExport
metadata:
  name: example.kcp.io
spec:
  resources:
    - group: example.kcp.io
      name: widgets
      schema: v220801.widgets.example.kcp.io
      storage:
        crd: {}
```

At a minimum, you specify the resource group, resource name, name of the `APIResourceSchema` and storage type in `spec.resources`. `APIResourceSchemas` must be in the same workspace as the `APIExport` (and therefore no workspace name or path is required here).

You can optionally configure the following additional aspects of an `APIExport`:

- its identity
- what permissions consumers of your exported APIs are granted
- API resources from other sources (built-in types and/or from other `APIExport`s) that your controllers need to access
  for your service to function correctly

We'll talk about each of these next.

### APIExport Identity

Each API resource type is defined by an API group name and a resource name. Each API resource type can further be
distinguished by an API version. For example, the `roles.rbac.authorization.k8s.io` resource that we frequently interact
with is in the `rbac.authorization.k8s.io` API group and its resource name is `roles`.

In a Kubernetes cluster, it is impossible to define the same API `<group>,<resource>,<version>` multiple times; i.e., it
does not support competing definitions for `rbac.authorization.k8s.io,roles,v1` or any other API resource type.

In kcp, however, it is possible for multiple API providers to each define the same API `<group>,<resource>,<version>`,
_without interference_! This is where `APIExport` "identity" becomes critical.

When you create an `APIExport` and you don't specify its identity (as is the case in the `example.kcp.io` example
above), kcp automatically generates one for you. The identity is always stored in a secret in the same workspace as
the `APIExport.` By default, it is created in the `kcp-system` namespace in a secret whose name is the name of
the `APIExport`.

An `APIExport`'s identity key is similar to a private key; you should never share it with anyone.

The identity's **hash** (`status.identityHash`) is similar to a public key; it is not private and there are times
when other consumers of your exported APIs need to know and reference it, for example in a
[permission claim](#permission-claims) on one of your resources. With the alpha `IdentityAgnosticPermissionClaims`
feature gate enabled, permission claims no longer reference it.

Given 2 Workspaces, each with its own `APIExport` that exports `widgets.example.kcp.io`, kcp uses the identity hash (in
a mostly transparent manner) to ensure the correct instances associated with the appropriate `APIResourceSchema` are
served to clients. See [Build Your Controller](#build-your-controller) for more information.

#### Sharing an identity with another APIExport

Two `APIExports` whose secrets carry the same `key` have the same identity: they serve the same resources out of the
same storage, which is how an `APIExport` is split into two or moved to another workspace without touching the
consumers' objects. Today that works by copying the secret, and it keeps working.

kcp shows every identity as an `APIIdentity` (`admin.kcp.io`), listed read-only in the
[Admin workspace](../sharding/shards.md#the-admin-workspace-admin) with `kubectl ws use :admin`. The view is computed
from the `APIExports` of all shards, as replicated to the cache server; nothing is stored. The oldest `APIExport` holding
an identity is its **owner**, every other `APIExport` whose secret carries the same `key` is a **holder**, and the entry
names both. An identity with holders carries the `Shared` condition. The view does not change who may serve an identity,
which is still whoever has the secret; it makes sharing visible.

When the owner's `APIExport` is deleted, the oldest holder becomes the owner. An identity no `APIExport` holds any more
has no entry; the next `APIExport` whose secret carries the original `key` brings it back.
`status.identityHash` is immutable once set.

### Permission Claims

!!! note "Feature gate: `IdentityAgnosticPermissionClaims` (alpha, off by default)"
    kcp has two modes for claims on resources that another `APIExport` exports. The mode is chosen with the alpha
    feature gate `IdentityAgnosticPermissionClaims`, which is off by default. To enable it, start **every** shard
    with `--feature-gates=IdentityAgnosticPermissionClaims=true`.

    - **Gate off (default):** claims work as they always have. A claim on a resource of another `APIExport` must
      carry that `APIExport`'s `identityHash`, and no `claim` RBAC is involved.
    - **Gate on:** a claim names only a group and a resource and resolves in each consumer workspace, as described
      in [Claiming resources of another APIExport](#claiming-resources-of-another-apiexport). Enabling the gate
      changes the following:
        - `identityHash` must be empty on every claim, in `APIExport` and `APIBinding`, in every API version.
          Creates and updates that set it are rejected by admission.
        - A hash stored on an existing object before the gate was enabled is ignored.
        - A claim on a resource of another `APIExport` is served only after the workspace of that `APIExport`
          (the producer) grants the `claim` verb to the claiming provider, as described in
          [Opening a resource to claimers](#opening-a-resource-to-claimers). Until then, requests for consumer
          workspaces of that producer are forbidden, and wildcard lists leave their objects out. Existing claims
          stop being served until the producer has granted `claim`.

    Claims on built-in resources (for example `configmaps`) and on `apis.kcp.io` resources work the same in both
    modes and never carry an `identityHash`.

When a consumer creates an `APIBinding` that binds to an `APIExport`, the API provider who owns the `APIExport`
implicitly has access to instances of the exported APIs in the consuming workspace. There are also times when the API
provider needs to access additional resource data in a consuming workspace. These resources might come from other
APIExports the consumer has created `APIBindings` for, or from APIs that are built in to kcp.

The API provider requests access to these additional resources by adding `PermissionClaims` for the desired API's
group, resource, and (with the feature gate off) identity hash to their `APIExport`. The API provider is responsible for specifying what operations
are required for the requested resource by setting the appropriate
[API verbs](https://kubernetes.io/docs/reference/using-api/api-concepts/#api-verbs).
Let's take the example `APIExport` from above and add permission claims for `ConfigMaps` and `Things`:

```yaml
apiVersion: apis.kcp.io/v1alpha2
kind: APIExport
metadata:
  name: example.kcp.io
spec:
  resources:
    - group: example.kcp.io
      name: widgets
      schema: v220801.widgets.example.kcp.io
      storage:
        crd: {}
  permissionClaims:
  - group: "" # (1)
    resource: configmaps
    verbs: ["get", "list", "create"] # (2)
  - group: somegroup.kcp.io
    resource: things
    identityHash: 5fdf7c7aaf407fd1594566869803f565bb84d22156cef5c445d2ee13ac2cfca6 # (3)
    verbs: ["*"] # (4)
```

1. This is how you specify the core API group
2. Verbs is a list of the [API verbs](https://kubernetes.io/docs/reference/using-api/api-concepts/#api-verbs)
3. By default, to claim another exported API you must include its `identityHash`, which you find in the
   `status.identityHash` of that `APIExport`. With the `IdentityAgnosticPermissionClaims` feature gate on, leave the
   field out; see [Claiming resources of another APIExport](#claiming-resources-of-another-apiexport)
4. `"*"` is a special "verb" that matches any possible verb

This is essentially a request from the API provider, asking each consumer to grant permission for the claimed
resources. The consumer can, via `APIBinding`, accept or reject the service provider's request to access these
resources, i.e. accept or reject PermissionClaims.

Additionally, the consumer can choose between giving access to all instances (objects) of a claimed resource
and giving access only to a subset of instances. In the latter case, the consumer can specify labels when accepting
the PermissionClaim, so the service provider can only access instances which have these specified labels
(this is also known as a label selector). The claiming `APIExport` can propose such a selector with the optional
`defaultSelector` field of the claim.

The set of operations that the service provider can perform on the claimed resource is the intersection of the verbs
defined in the `APIExport` and the verbs accepted in the appropriate `APIBinding`.

For more details, see the section on [APIBindings](#apibinding).

#### Claiming resources of another APIExport

!!! note "Applies with the `IdentityAgnosticPermissionClaims` feature gate on"
    This section and its subsections describe the behaviour with the alpha `IdentityAgnosticPermissionClaims`
    feature gate enabled. With the gate off (the default), a claim selects the producer by its `identityHash`, and
    no `claim` grant is needed.

A claim on a resource that is neither built in to kcp nor part of the `apis.kcp.io` group refers to a resource that
some other `APIExport` (the **producer**) exports. The claim does not name the producer. Instead, in each consumer
workspace the claim resolves to whatever producer that workspace's `APIBinding` serves for the claimed group and
resource (the `APIBinding` whose `status.boundResources` lists it). Two consumers can therefore bind `things` from two
different producers, and one claim covers both. Adding another producer, or moving a producer to another identity,
needs no change to the claim.

Three parties have to agree before the claiming provider (the **claimer**) can access a claimed resource of another
`APIExport`:

1. the **claimer** lists the claim in its `APIExport`,
2. the **consumer** accepts the claim in its `APIBinding` to the claimer's `APIExport` (see
   [APIBinding](#apibinding)), and
3. the **producer** opens the resource to claimers with RBAC in its own workspace (see below).

Claims on built-in resources and on `apis.kcp.io` resources only need the first two.

##### Opening a resource to claimers

The producer grants the verb `claim` on the group and resource with an ordinary `ClusterRole` and
`ClusterRoleBinding` in the workspace of the producer's `APIExport`. The subjects are the users and groups that access
the claimer's `APIExport` virtual workspace, prefixed with `apis.kcp.io:binding:`, the same prefix the
[maximal permission policy](#maximal-permission-policy) uses. Service accounts are rewritten the same way:
`system:serviceaccount:<namespace>:<name>` from logical cluster `<cluster>` becomes
`apis.kcp.io:binding:system:kcp:serviceaccount:<cluster>:<namespace>:<name>`.

The `claim` grant on `things` covers requests to the main resource only. To let claimers reach the `status`
subresource, also grant `things/status`. Kubernetes RBAC has no `things/*` form; list every subresource you want to
open, or use the `*/status` wildcard to open the `status` subresource of every resource in the group.

The following example has three workspaces. `root:things-provider` exports `things.somegroup.kcp.io`,
`root:api-provider` exports `example.kcp.io` and claims `things`, and `root:consumer` binds both.

```yaml title="Producer workspace root:things-provider: open things to the example.kcp.io controller"
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: things-claimable
rules:
- apiGroups: ["somegroup.kcp.io"]
  resources: ["things", "things/status"] # (1)
  verbs: ["claim"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: things-claimable:example-controller
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: things-claimable
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: User
  name: apis.kcp.io:binding:example-controller # (2)
```

1. Subresources are listed explicitly; `things` alone does not cover `things/status`.
2. `example-controller` is the user the claimer's controller uses against the `example.kcp.io` virtual workspace.
   A `Group` subject with the same prefix works as well.

```yaml title="Claimer workspace root:api-provider: the claiming APIExport"
apiVersion: apis.kcp.io/v1alpha2
kind: APIExport
metadata:
  name: example.kcp.io
spec:
  resources:
    - group: example.kcp.io
      name: widgets
      schema: v220801.widgets.example.kcp.io
      storage:
        crd: {}
  permissionClaims:
  - group: somegroup.kcp.io
    resource: things
    verbs: ["get", "list", "watch", "update"]
```

```yaml title="Consumer workspace root:consumer: bind the producer and accept the claim"
apiVersion: apis.kcp.io/v1alpha2
kind: APIBinding
metadata:
  name: things
spec:
  reference:
    export:
      name: things.somegroup.kcp.io
      path: "root:things-provider"
---
apiVersion: apis.kcp.io/v1alpha2
kind: APIBinding
metadata:
  name: example.kcp.io
spec:
  reference:
    export:
      name: example.kcp.io
      path: "root:api-provider"
  permissionClaims:
  - group: somegroup.kcp.io
    resource: things
    verbs: ["get", "list", "watch", "update"]
    state: Accepted
    selector:
      matchAll: true
```

##### How the claim is enforced

The `claim` check is not done when the `APIExport` or the `APIBinding` is written: at that time kcp cannot know which
producers consumers will bind. It runs on every request to the claimed resource in the claimer's `APIExport` virtual
workspace:

- A request for one consumer workspace (`/clusters/<consumer>/...`) resolves the producer of that workspace and asks
  the producer's workspace whether the prefixed request user may `claim` the resource (and subresource). If the
  producer does not grant it, the request is forbidden.
- A wildcard list or watch (`/clusters/*/...`) returns only objects from consumer workspaces whose producer grants
  `claim`. Objects from other producers are left out.
- If the claim resolves to no producer on a shard (no consumer there both accepted the claim and binds the resource),
  the result is empty.
- Revoking the grant, by deleting the `ClusterRoleBinding` or removing `claim` from the `ClusterRole`, takes effect
  on the next request once the cached authorization decision has expired. kcp caches an allowed decision for up to
  five minutes and a denied one for up to five seconds, so a new grant takes effect within seconds while a
  revoked one can stay usable for up to five minutes.
- The producer's [maximal permission policy](#maximal-permission-policy), if it has one, still applies on top of the
  `claim` grant.

### Maximal Permission Policy

If you want to set an upper bound on what is allowed for a consumer of your exported APIs. you can set a "maximal
permission policy" using standard RBAC resources. This is optional; if the policy is not set, no upper bound is applied,
and a consuming user is authorized based on the RBAC configuration in the consuming workspace.

The maximal permission policy consists of RBAC `(Cluster)Roles` and `(Cluster)RoleBindings`. Incoming requests to a
workspace that binds to an APIExport are additionally checked against
these rules, with the username and groups prefixed with `apis.kcp.io:binding:`.

For example: we have an `APIExport` in the `root` workspace called `tenancy.kcp.io` that provides APIs
for `workspaces` and `workspacetypes`:

```yaml
apiVersion: apis.kcp.io/v1alpha2
kind: APIExport
metadata:
  name: tenancy.kcp.io
spec:
  resources:
  - group: tenancy.kcp.io
    name: workspaces
    schema: v250421-25d98218b.workspaces.tenancy.kcp.io
    storage:
      crd: {}
  - group: tenancy.kcp.io
    name: workspacetypes
    schema: v250603-d4d365c8e.workspacetypes.tenancy.kcp.io
    storage:
      crd: {}
  maximalPermissionPolicy:
    local: {} # (1)
```

1. `local` is the only supported option at the moment. "Local" means the RBAC policy is defined in the same
   workspace as the `APIExport`.

We don't want users to be able to mutate the `status` subresource, so we set up
a maximal permission policy to limit what users can do:

```yaml title="Tenancy APIExport Maximal Permission Policy ClusterRole"
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: system:kcp:apiexport:tenancy:maximal-permission-policy
rules:
- apiGroups: ["tenancy.kcp.io"]
  verbs: ["*"] # (1)
  resources:
  - workspaces
  - workspacetypes
- apiGroups: ["tenancy.kcp.io"]
  verbs: ["list","watch","get"] # (2)
  resources:
  - workspaces/status
  - workspacetypes/status
```

1. Users can perform any/all actions on the main resources
2. Users can only get/list/watch the status subresources

```yaml title="Tenancy APIExport Maximal Permission Policy ClusterRoleBinding"
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: system:kcp:authenticated:apiexport:tenancy:maximal-permission-policy
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: system:kcp:apiexport:tenancy:maximal-permission-policy
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: Group
  name: apis.kcp.io:binding:system:authenticated # (1)
```

1. Note the `apis.kcp.io:binding:` prefix; this identifies this `ClusterRoleBinding` as part of the maximal
   permission policy. It applies to `system:authenticated`.

Now imagine a user named `unicorn` with group `system:authenticated`. They create a workspace named
`magic` and bind to the `tenancy.kcp.io` APIExport from the workspace `root`. What actions `unicorn` is allowed to
perform in the `magic` workspace must be granted by **both**:

1. the standard RBAC authorization flow in the `magic` workspace; i.e., `(Cluster)Roles` and `(Cluster)RoleBindings`
   in the `magic` workspace itself, **and**
2. the maximal permission policy RBAC settings configured in the `root` workspace for the `tenancy` APIExport

## Build Your Controller

Controllers to reconcile resources backed by `APIExports` can be developed with kcp's [controller-runtime fork](https://github.com/kcp-dev/controller-runtime). The fork follows upstream and allows to write both kcp-aware and vanilla Kubernetes controllers at the same time. There is an [example controller](https://github.com/kcp-dev/controller-runtime/tree/kcp-0.18/examples/kcp) that serves as reference for implementations.

When reconciling exported APIs, controllers usually interact with the API resources of said `APIExport` through a [virtual workspace](../workspaces/virtual-workspaces.md). Because kcp can be sharded, it is possible that there are multiple virtual workspaces (across the different shards) that show a subset of API resources created across a sharded kcp instance.

### Endpoint Slices

!!! information "Changed with kcp v0.28"
    Previous versions of kcp did not automatically create an `APIExportEndpointSlice`. Check their respective versioned documentation for details.

Since kcp is a sharded system, global access to the resources exposed via an `APIExport` is not trivial and can mean that a service provider has to connect to multiple shard endpoints to get the "full picture". This behaviour of kcp is reflected in `APIExportEndpointSlices`. They return a list of endpoints to connect to for a particular `APIExport`. kcp creates one global `APIExportEndpointSlice` per `APIExport` automatically. So unless a certain partition of the kcp installation should be targeted, it is not required to create one manually. If you wish to disable this behaviour, label your `APIExport` with `apiexports.apis.kcp.io/skip-endpointslice=true`.

An API provider that implements a controller can optionally also create an `APIExportEndpointSlice` themselves. This will "slice and dice" the list of available virtual workspace endpoints based on [Partitions](../sharding/partitions.md). This is what it looks like:

```yaml title="APIExportEndpointSlice for a partition's virtual workspace endpoints"
kind: APIExportEndpointSlice
apiVersion: apis.kcp.io/v1alpha1
metadata:
    name: example-gcp-europe
spec:
    export:
        path: root # (1)
        name: example.kcp.io
    # optional
    partition: cloud-region-gcp-europe-xdfgs # (2)
```

1. The workspace path at which the `APIExport` sits. This can be in a different workspace than the `APIExportEndpointSlice`.
2. The `Partition` object targeted by this endpoint slice.

Based on this, only virtual workspace URLs for the `cloud-region-gcp-europe-xdfgs` partition will be populated into this endpoint slice. If you wish to get a full list of virtual workspace endpoints, just omit the `spec.partition` field from the example above.

Once created, the `status` field of the `APIExportEndpointSlice` will be populated according to its specification:

```shell
$ kubectl get apiexportendpointslice example-gcp-europe -o yaml
kind: APIExportEndpointSlice
apiVersion: apis.kcp.io/v1alpha1
metadata:
    name: example-gcp-europe
...
status:
    endpoints
        - url: https://host1:6443/services/apiexport/root/example.kcp.io
        - url: https://host2:6443/services/apiexport/root/example.kcp.io
...
```

Controller implementations need to watch the `APIExportEndpointSlice` and use all endpoints provided by the status. Each virtual workspace endpoint is its own Kubernetes-like API endpoint. This means that it's likely necessary to spin up managers that each "own" one of the endpoints and process them.

### Authorization

Controllers need to run with proper authorization. That means they need to be able to access the `APIExportEndpointSlice` above (read-only access is sufficient). The `ClusterRole` in the workspace hosting the `APIExportEndpointSlice` could look like this:

```yaml title="ClusterRole for APIExportEndpointSlice access"
kind: ClusterRole
apiVersion: rbac.authorization.k8s.io/v1
metadata:
  name: example.kcp.io:access-endpointslice
rules:
- apiGroups: ["apis.kcp.io"]
  verbs: ["list", "watch", "get"]
  resources:
  - apiexportendpointslices
```

In addition, the user used by the controller needs to be authorized to access the content of the `APIExport` virtual workspace. For that, authorization needs to be given for the `content` subresource of the `APIExport` resource (which might exist in a different workspace than the `APIExportEndpointSlice`). A suitable `ClusterRole` would look like this:

```yaml title="ClusterRole for APIExport content access"
kind: ClusterRole
apiVersion: rbac.authorization.k8s.io/v1
metadata:
  name: example.kcp.io:access-content
rules:
- apiGroups: ["apis.kcp.io"]
  verbs: ["*"] # (1)
  resources:
  - apiexports/content
  resourceNames:
  - example.kcp.io
```

1. Allows read and write access to resources created from this `APIExport` across all workspaces

<!--

## APIResourceSchema Evolution & Maintenance

TODO
- conversions
- doc when it's ok to delete "old"/no longer used APIResourceSchemas

-->

## Bind to Exported APIs

### APIBinding

`APIBindings` are used to import API resources. They contain a reference to an `APIExport` using the name and kcp workspace path of an `APIExport` and will bind all APIs defined in the `APIExport` to your workspace. The reference path needs to be provided to you by the provider of the API or an external cataloging solution. Alternatively the provider of the api could give you read permissions on the `APIExport` in their workspace.

Returning to our previous example, we can use the following `APIBinding` to import the widgets api.

```yaml
apiVersion: apis.kcp.io/v1alpha2
kind: APIBinding
metadata:
  name: example.kcp.io
spec:
  reference:
    export:
      name: example.kcp.io
      path: "root:api-provider" # path of your api-provider workspace
```

#### Permission Claims

Furthermore, `APIBindings` provide the `APIExport` owner access to additional resources defined in an `APIExport`'s
permission claims list. Permission claims must be accepted by the user explicitly, before this access is granted.
The resources can be builtin Kubernetes resources or resources bound with other `APIBindings`.

By default, a claim in the `APIBinding` matches the claim in the `APIExport` by group, resource and `identityHash`,
so a claim on a resource of another `APIExport` repeats that `APIExport`'s `identityHash`.

With the `IdentityAgnosticPermissionClaims` feature gate on, `identityHash` is left empty and a claim matches by group
and resource. Accepting a claim on a resource bound with another `APIBinding` then gives the `APIExport` owner access
to the objects of whichever `APIExport` this workspace binds the resource from, and only if that `APIExport`'s
workspace grants the `claim` verb to the `APIExport` owner. See
[Claiming resources of another APIExport](#claiming-resources-of-another-apiexport).

!!! information
    When an `APIExport` is changed after workspaces have bound to it, new or changed APIs are automatically propagated
    to all `APIBindings`. New permission claims on the other hand are NOT automatically accepted.

Returning to our example, we can grant the requested permissions in the `APIBinding`:

```yaml
apiVersion: apis.kcp.io/v1alpha2
kind: APIBinding
metadata:
  name: example.kcp.io
spec:
  reference:
    export:
      name: example.kcp.io
      path: "root:api-provider" # path of your api-provider workspace
  permissionClaims:
  - resource: configmaps
    verbs: ["get", "list", "create"]
    state: Accepted
    selector:
      matchAll: true
  - resource: things
    group: somegroup.kcp.io
    identityHash: 5fdf7c7aaf407fd1594566869803f565bb84d22156cef5c445d2ee13ac2cfca6 # leave out with the IdentityAgnosticPermissionClaims gate on
    verbs: ["*"]
    state: Accepted
    selector:
      matchAll: true
```

It should be noted that `APIBindings` do not create `CRDs` or `APIResourceSchemas` in the workspace.
Instead APIs are directly bound using Kubernetes' internal binding mechanism behind the scenes.

##### Verbs

Operations allowed on the resources for which permission claims are accepted is defined as the intersection of
the verbs in the APIBinding and the verbs in the appropriate APIExport.

##### Selector

`APIBindings` allow API consumers to scope an API provider's access to claimed resources via the `selector` field on
a permission claim. This means that providers will only be able to see and access those objects matched by
the `selector`.

There are two types of selectors at the moment:

- `matchAll`: gives the service provider access to all objects of a claimed resource
- label selector: gives the service provider access only to objects which are satisfying the given label selector

The `matchAll` selector is shown in the example above.

A label selector can be defined using `matchLabels` or `matchExpressions`:

- `matchLabels` specifies a set of labels (key-value pairs). For the selector to match, **all** of the listed labels
  must be present on the object.
- `matchExpressions` specifies a set of expressions that are evaluated against object’s labels. If multiple expressions
  are specified, **all must evaluate to `true`** for the selector to match.

```yaml
...
  permissionClaims:
  - resource: configmaps
    verbs: ["get", "list", "create"]
    state: Accepted
    selector:
      matchLabels:
        env: prod
        app: logbook
  - resource: things
    group: somegroup.kcp.io
    identityHash: 5fdf7c7aaf407fd1594566869803f565bb84d22156cef5c445d2ee13ac2cfca6 # leave out with the IdentityAgnosticPermissionClaims gate on
    verbs: ["*"]
    state: Accepted
    selector:
      matchExpressions:
        - key: env
          operator: In
          values: ["prod", "staging"]
```

!!! information
    Special attention is needed by the service provider when creating or updating an object via the APIExport Virtual
    Workspace. If `matchLabels` is used, the specified labels will be automatically applied to the object that's being
    applied even if not specified by the service provider. However, that's not the case for `matchExpressions`,
    in which case the service provider needs to explicitly specify labels upon applying the object.

---

In practice, bound APIs behave similarly to other resources in kcp or Kubernetes. This means you can query for imported APIs using `kubectl api-resources`. Additionally you can use `kubectl explain` to get a detailed view on all fields of the API.

```sh
# inside consumer workspace
$ kubectl api-resources --api-group='example.kcp.io'

NAME      SHORTNAMES   APIVERSION                NAMESPACED   KIND
widgets                example.kcp.io/v1alpha1   false        Widget
```

Furthermore, you can use the `.status.boundResources` field to precisely identify which `APIResourceSchemas` have been imported.

## Resource storage

When defining a resource in an APIExport, its storage is set to `crd` by default. This means the export's consumers will be able to interact with that resource as-if it had regular CRD semantics: creating, getting, listing, updating, patching and deleting all happen local to the APIBinding's workspace. Consequently, objects of this resource "live" in this workspace, and are backed by their own distinct objects in the etcd store.

```yaml
apiVersion: apis.kcp.io/v1alpha2
kind: APIExport
metadata:
  name: example.kcp.io
spec:
  resources:
    - group: example.kcp.io
      name: widgets
      schema: v220801.widgets.example.kcp.io
      # (1)
      # storage:
      #   crd: {}
```

1. The `storage` block with `crd` declaration below is implicit. No need to define it manually.


### Virtual resources

!!! warning
    As of 0.29, this feature is of alpha-version quality. To use it, enable the `CachedAPIs` feature gate.

An APIExport resource may be defined with `virtual` storage. This means the resource is provided by a [virtual workspace](../workspaces/virtual-workspaces.md), and is projected into APIBinding's workspace.

```yaml
apiVersion: apis.kcp.io/v1alpha2
kind: APIExport
metadata:
  name: compute.cloud.example.com
spec:
  resources:
  - group: cloud.example.com
    name: cpuflavors
    schema: v250801.cpuflavors.cloud.example.com
    storage:
      virtual:
        reference: # (1)
          apiGroup: cache.kcp.io
          kind: ClusterCachedResourceEndpointSlice
          name: cpuflavors-v1
        identityHash: cd2eb0837... # (2)

```

1. The `reference` block defines a reference to an [endpoint slice](#endpoint-slices) object.
2. The `identityHash` refers to the identity hash owned by the virtual resource. This is different from the APIExport identity hash.

kcp currently supports one such virtual resource: see [ClusterCachedResource API](./cached-resources.md) for more information.

Virtual resources are generic, and as long as the source virtual workspace implements the endpoint slice machinery, it can be used in APIExport's `virtual` storage definition.
