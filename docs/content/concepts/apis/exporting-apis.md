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

### Multi-version schemas and conversion

An `APIResourceSchema` can declare multiple versions (one storage version, additional
served versions), similar to a CRD. To convert between those versions, create an
[`APIConversion`](./api-conversion.md) object with the **same name** as the schema and
define field mappings (with optional CEL transformations). You need to enable the `APIConversion`
feature gate to use it.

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
when other consumers of your exported APIs need to know and reference it.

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

When a consumer creates an `APIBinding` that binds to an `APIExport`, the API provider who owns the `APIExport`
implicitly has access to instances of the exported APIs in the consuming workspace. There are also times when the API
provider needs to access additional resource data in a consuming workspace. These resources might come from other
APIExports the consumer has created `APIBindings` for, or from APIs that are built in to kcp.

The API provider requests access to these additional resources by adding `PermissionClaims` for the desired API's
group, resource, and identity hash to their `APIExport`. The API provider is responsible for specifying what operations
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
    verbs: ["get", "list", "create"] # (3)
  - group: somegroup.kcp.io
    resource: things
    identityHash: 5fdf7c7aaf407fd1594566869803f565bb84d22156cef5c445d2ee13ac2cfca6 # (2)
    verbs: ["*"] # (4)
```

1. This is how you specify the core API group
2. To claim another exported API, you must include its `identityHash`
3. Verbs is a list of the [API verbs](https://kubernetes.io/docs/reference/using-api/api-concepts/#api-verbs)
4. `"*"` is a special "verb" that matches any possible verb

This is essentially a request from the API provider, asking each consumer to grant permission for the claimed
resources. The consumer can, via `APIBinding`, accept or reject the service provider's request to access these
resources, i.e. accept or reject PermissionClaims.

Additionally, the consumer can choose between giving access to all instances (objects) of a claimed resource
and giving access only to a subset of instances. In the latter case, the consumer can specify labels when accepting
the PermissionClaim, so the service provider can only access instances which have these specified labels
(this is also known as a label selector).

The set of operations that the service provider can perform on the claimed resource is the intersection of the verbs
defined in the `APIExport` and the verbs accepted in the appropriate `APIBinding`.

For more details, see the section on [APIBindings](#apibinding).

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

### Server-Side Apply

Server-side apply through the `APIExport` virtual workspace behaves like it does in a workspace: fields that the applier stops sending are removed from the object. A few things are specific to the virtual workspace:

- Creating an object through server-side apply requires the `create` verb in addition to `patch`.
- For resources from permission claims, creating an object results in a second write to the object that records the field ownership. Until then, a field manager with the prefix `kcp-vw-apply-` can show up in `metadata.managedFields`. If that write fails, the next server-side apply of the same field manager through the virtual workspace catches up. Dry runs do not, and can report a conflict with that field manager until then.
- For resources from permission claims, applying to an existing object is first sent to the workspace as a dry run, to check that the result still matches the claim. Admission webhooks in the workspace are called for both requests.
- If other clients constantly change the object, an apply can fail with a conflict that says that the object has been modified. Retry the request in this case. Unlike for conflicts with other field managers, forcing it does not help.
- Labels from the `matchLabels` of a permission claim selector are kept, even if the applier stops sending them. Requests that would violate its `matchExpressions` are rejected.
- Server-side apply of the `scale` subresource is stored as an update, and has to be forced to change the number of replicas. Without `--force-conflicts` it fails with a conflict, even if the field manager set the replicas itself.

#### Cleaning up objects applied with earlier versions

Earlier versions of kcp stored server-side apply requests made through the virtual workspace as updates. The affected objects have an entry with `operation: Update` for the applier in `metadata.managedFields`, and the fields listed there are not removed when the applier stops sending them. kcp does not change such entries on its own, because they look the same as those of regular updates by the same field manager.

If your field manager only ever uses server-side apply, you can convert the entry once per object. First apply the desired state, then replace the `Apply` entry of the manager with its `Update` entry, and apply the desired state again. Before you do:

- Check which other field managers own fields that you apply. `--force-conflicts` takes these fields over from them, for example `spec.replicas` from an autoscaler. Running the first command with `--dry-run=server` and without `--force-conflicts` lists the conflicts.
- Use a manifest with a single object, and run the script once for each object. It works both in the workspace of the object and through the virtual workspace.
- The script does not convert the ownership of fields that were applied through the `status` subresource.

Run this as a script, so that it stops at the first error:

```sh
set -e
MANAGER=my-controller

kubectl apply --server-side --force-conflicts --field-manager="$MANAGER" -f widget.yaml

kubectl get -f widget.yaml --show-managed-fields -o json > current.json

jq --arg m "$MANAGER" '
  def main: .manager == $m and (.subresource // "") == "";
  [.metadata.managedFields[] | select(main and .operation == "Update")] as $updates
  | if ($updates | length) > 1 then error("\($m) has Update entries for several API versions")
  elif ($updates | length) == 1 then [
    {op: "replace", path: "/metadata/resourceVersion", value: .metadata.resourceVersion},
    {op: "replace", path: "/metadata/managedFields", value: [
      .metadata.managedFields[]
      | select((main and .operation == "Apply") | not)
      | if main then .operation = "Apply" else . end
    ]}
  ] else [] end' current.json > patch.json

kubectl patch -f widget.yaml --type=json --patch-file=patch.json

kubectl apply --server-side --force-conflicts --field-manager="$MANAGER" -f widget.yaml
```

The script stops if the manager has `Update` entries for several API versions, because only one of them can be converted without losing the ownership of the fields in the others.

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
    identityHash: 5fdf7c7aaf407fd1594566869803f565bb84d22156cef5c445d2ee13ac2cfca6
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
    identityHash: 5fdf7c7aaf407fd1594566869803f565bb84d22156cef5c445d2ee13ac2cfca6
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
