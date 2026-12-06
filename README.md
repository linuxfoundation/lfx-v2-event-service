# LFX V2 Event Service

LFX V2 Event Service

## Service Setup

**Delete this section after working through the template PRs:**

- [ ] [Merge the OpenTofu PR](https://github.com/linuxfoundation/lfx-v2-opentofu/pull/297) to create service accounts used in the ArgoCD PR
- [ ] [Merge the ArgoCD PR](https://github.com/linuxfoundation/lfx-v2-argocd/pull/2233) to deploy the new service
- [ ] [Merge the Backstage Config PR](https://github.com/linuxfoundation/lfx-backstage/pull/100) to sync the service into Backstage


## Getting Started

1. Regenerate the Goa API code after changing anything in `design/`:

   ```bash
   make apigen
   ```

   Commit the resulting `gen/` directory along with your other changes; the container build compiles it as committed.
2. Implement your service logic in `internal/service/service.go` and wire any dependencies in `internal/container/container.go`.
