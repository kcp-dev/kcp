# Workspace Termination

Workspace termination in kcp involves setting up optional cleanup logic when a Workspace is marked for deletion. This process is managed through `terminators`, which are enabled via `WorkspaceType` objects. In kcp, Terminators are the counterpart to [initializers](workspace-initialization.md). This document covers how to configure terminators, the necessary RBAC permissions, URL schemes, and the reasons for using terminators.

## Terminators

Terminators are used to customize the cleanup of workspaces and required resources. Terminators are defined in `WorkspaceType` objects and will be propagated to Workspaces and LogicalClusters. By doing this, users can create controllers processing `LogicalClusters` and running custom cleanup logic. Afterwards the controller has to remove its corresponding terminator. Once all terminators are removed, a logical cluster will be deleted. After a logical-cluster is deleted, its workspace is also ready for deletion.

Terminators are meant to be used specifically to customize deletion logic of LogicalClusters. For resources inside your workspace, you can use traditional Kubernetes finalizers.

### Defining Terminators in WorkspaceTypes

A `WorkspaceType` can specify having a terminator using the `terminator` field. Here is an example of a `WorkspaceType` with a terminator.

```yaml
apiVersion: tenancy.kcp.io/v1alpha1
kind: WorkspaceType
metadata:
  name: example
spec:
  terminator: true
  terminatorPermissions:
  - apiGroups: [""]
    resources: ["configmaps"]
    verbs: ["get", "list", "delete"]
  defaultChildWorkspaceType:
    name: universal
    path: root
```

Each terminator has a unique name, which gets automatically generated using  `<workspace-path-of-WorkspaceType>:<WorkspaceType-name>`. So for example, if you were to apply the aforementioned `WorkspaceType` in the `root` workspace, your terminator would be called `root:example`.

Since `WorkspaceType.spec.terminators` is a boolean field, each `WorkspaceType` comes with a single terminator by default. However each `WorkspaceType` inherits the terminators of its parent WorkspaceType. As a result, it is possible to have multiple terminators on a `WorkspaceType` using [WorkspaceType Extension](../../concepts/workspaces/workspace-types.md#workspace-type-extensions-and-constraints)

In the following example, `child` inherits the terminators of `parent`. As a result, child workspaces will have the `root:child` and `root:parent` terminators set.

```yaml
apiVersion: tenancy.kcp.io/v1alpha1
kind: WorkspaceType
metadata:
  name: child
spec:
  terminator: true
  terminatorPermissions:
  - apiGroups: [""]
    resources: ["configmaps"]
    verbs: ["get", "list", "delete"]
  extend:
    with:
    - name: parent
      path: root
```

### Enforcing Permissions for Terminators

The non-root user must have the `terminate` verb on the `WorkspaceType` that the terminator is for. This ensures that only authorized users can perform termination actions using the virtual workspace endpoint. Here is an example of the `ClusterRole`.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: terminate-example-workspacetype
rules:
  - apiGroups: ["tenancy.kcp.io"]
    resources: ["workspacetypes"]
    resourceNames: ["example"]
    verbs: ["terminate"]
```

You can then bind this role to a user or a group.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: terminate-example-workspacetype-binding
subjects:
  - kind: User
    name: user1
    apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: ClusterRole
  name: terminate-example-workspacetype
  apiGroup: rbac.authorization.k8s.io
```

### Workspace Lifecycle During Termination

A workspace under deletion goes through two distinct phases:

| Phase | When | Content access | Purpose |
|---|---|---|---|
| `Terminating` | `deletionTimestamp` is set **and** `status.terminators` is non-empty | Allowed (terminator controllers + standard authorization) | Terminator controllers run their cleanup logic |
| `Deleting` | `deletionTimestamp` is set **and** `status.terminators` is empty | Allowed | Standard kube finalization (GC, namespace deletion, finalizers on in-workspace resources) |

The phase is visible on the `Workspace` and the underlying `LogicalCluster`. Once the `LogicalCluster` object
itself is deleted, the parent `Workspace` finishes deletion as well.

### Scoping Terminator Content Access

The `terminate` verb above only gates **access to the terminating virtual workspace**. To control what the
terminator controller is allowed to do **inside** the workspace it's tearing down, declare its permissions on the
`WorkspaceType`. The semantics mirror those of [initializers](workspace-initialization.md#scoping-initializer-content-access).

#### Declarative scoped permissions

Set `spec.terminatorPermissions` on the `WorkspaceType` to a list of standard RBAC `PolicyRule`s. The terminating
VW content proxy forwards requests with the **controller's own identity** plus a synthetic group
`system:kcp:terminator:<terminator-name>`. The group only identifies the terminator: the shard's authorizer
allows a request if these rules cover it, and checks like the maximal permission policy of bound APIs still apply.

```yaml
apiVersion: tenancy.kcp.io/v1alpha1
kind: WorkspaceType
metadata:
  name: example
spec:
  terminator: true
  terminatorPermissions:
    - apiGroups: [""]
      resources: ["*"]
      verbs: ["get", "list", "delete"]
    - apiGroups: ["apps"]
      resources: ["deployments"]
      verbs: ["get", "list", "delete"]
```

This has the following benefits:

- **Least privilege** — give terminator controllers exactly what they need to clean up, no more.
- **Clear audit attribution** — audit logs show the terminator controller's identity, not the impersonated owner.
- **Avoids cross-cluster impersonation problems** when the workspace owner is foreign to the workspace (e.g. a
  ServiceAccount from another cluster).
- **No materialized state** — rules live on the `WorkspaceType` and are evaluated per request; edits take effect
  immediately for all workspaces of that type.

The synthetic group prefix `system:kcp:terminator:*` is included in the front-proxy's
`--authentication-drop-groups` defaults, so clients cannot self-assert it from outside.

#### WorkspaceTypes without `terminatorPermissions`

`terminatorPermissions` is required when `terminator` is `true`. The `WorkspaceType` schema rejects a spec that sets
`terminator` without them.

Earlier versions impersonated the workspace owner for such types, which gave the controller cluster-admin in the
workspace. This is no longer supported. `WorkspaceType`s stored by an earlier version without `terminatorPermissions`
keep working for metadata and status updates, but any change to their spec must add the permissions. Until then the
content proxy answers their terminators with `403`. The terminators can still list and watch their `LogicalCluster`s
and remove themselves from `status.terminators`, so workspace deletion does
not get stuck.

Before you upgrade, find the affected `WorkspaceType`s in each workspace that defines types, and add the rules their
controllers need:

```sh
kubectl get workspacetypes -o json | jq -r '.items[] | select(.spec.terminator and ((.spec.terminatorPermissions // []) | length == 0)) | .metadata.name'
```

## Writing Custom Termination Controllers

Custom Termination Controllers are responsible for handling termination logic for custom WorkspaceTypes. They interact with kcp by:

1. Watching for `LogicalClusters` (the backing object behind Workspaces) which are marked for deletion and have the corresponding terminator set
2. Running any custom cleanup logic
3. Removing the corresponding terminator from the `.status.terminators` list of the `LogicalCluster` after cleanup logic has successfully finished

In order to simplify these processes, kcp provides the `terminating` virtual workspace.

### The `terminating` Virtual Workspace

As a service provider, you can use the `terminatingworkspaces` virtual workspace to manage workspace resources in the terminating phase. This virtual workspace allows you to fetch `LogicalCluster` objects which have a DeletionTimeStamp and request termination by a specific controller.

You can retrieve the url for the TerminatingVirtualWorkspace directly from the `.status.virtualWorkspaces` field of the corresponding `WorkspaceType`. Returning to our previous example using a custom `WorkspaceType` called "example", you will receive the following output:

```sh
$ kubectl get workspacetype example -o yaml
...
status:
  virtualWorkspaces:
  - url: https://<shard-url>/services/terminatingworkspaces/root:example
```

You can use this url to construct a kubeconfig for your controller. To do so, use the url directly as the `cluster.server` in your kubeconfig and provide the subject with sufficient permissions (see [Enforcing Permissions for Terminators](#enforcing-permissions-for-terminators))

### Practical Tips

When writing a custom terminator controller, the following needs to be taken into account:

* We strongly recommend to use [multicluster-runtime](https://github.com/kcp-dev/multicluster-runtime) to build your controller in order to properly handle which `LogicalCluster` originates from which workspace
* You need to update `LogicalClusters` using patches; They cannot be updated using the update api
