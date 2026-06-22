<!--
SYNTHETIC FIXTURE — invented org token only (NO client repo content).
SPIKE-3 §4 noise CLASS 4: public-domain SLD / subdomain labels harvested from
URLs and addresses in prose/README (sigs.k8s.io / ghcr.io / *.apache.org /
*.amazonaws.com / …). This is a PROSE (.md) file, so email-domain extraction
fires: each user@DOMAIN surfaces DOMAIN as a CategoryFQDN candidate. Every domain
below is a PUBLIC infrastructure/registry/foundation domain on the Wave-2
publicDomainSLDs allowlist, so isPublicSLDChild auto-KEEPs/drops it. The single
planted SYNTHETIC org token is the org-INTERNAL FQDN "api.orgcorp.internal" — its
registrable parent is ".internal" (NOT a public suffix, NOT on the allowlist), so
it MUST keep surfacing in both runs (recall preserved).

expected-noise (gazetteer should auto-KEEP/drop these public-infra FQDNs):
  sigs.k8s.io ghcr.io registry.k8s.io foo.apache.org bucket.s3.amazonaws.com
  build.azurewebsites.net docs.readthedocs.io pages.github.com mirror.golang.org
expected-signal (must STILL surface in top-N in both runs): orgcorp
-->
# Upstream & registry references

The release automation pulls from public infrastructure. Each automation account
is addressed at the public domain it integrates with (synthetic bot addresses):

- SIG tooling:        sig-bot@sigs.k8s.io
- Container registry: ci-bot@ghcr.io
- K8s image registry: img-bot@registry.k8s.io
- Apache mirrors:     mvn-bot@foo.apache.org
- Object storage:     s3-bot@bucket.s3.amazonaws.com
- Azure web hosting:  web-bot@build.azurewebsites.net
- Docs hosting:       docs-bot@docs.readthedocs.io
- GitHub pages:       pages-bot@pages.github.com
- Go module mirror:   go-bot@mirror.golang.org

The ONLY org-specific endpoint — an internal API host under the private
.internal TLD, which is NOT public infrastructure and MUST surface for review:

- Internal API owner:  api-team@api.orgcorp.internal
- Internal escalation: oncall@api.orgcorp.internal
