// Package inspect — lexicon.go
//
// Shared word-shape lexicon for the Phase-24 recall detectors (structnaming.go,
// nsclassify.go), reimplemented from the scale-validated spike prototype
// (.planning/spikes/inspect-pseudonymization/main.go). It bundles three things:
//
//  1. A natural-language DICTIONARY (curated FR + embedded EN floor + optional
//     system EN). A token in either dictionary is "word-like" → it is NEVER
//     auto-stripped as an org code (a real word is at most AMBIGUOUS). The EN
//     dictionary is seeded from an EMBEDDED public-domain wordlist
//     (lexicon_embed.go, quick-260612-hyz FIX 2a) so behavior is identical with
//     or without a system wordlist; /usr/share/dict/words, when readable, is
//     merged ADDITIVELY on top of the floor (REQ-24-9: tests must not depend on
//     a system wordlist — the embedded floor now guarantees that).
//
//  2. An ECOSYSTEM ALLOWLIST subset (CNCF / cloud / K8s well-known names + region
//     codes) — public, generic tokens that are NEVER org-specific. Used by the
//     namespace classifier (nsclassify.go) to KEEP a recognized ecosystem entity
//     and by the structured-naming detector to avoid surfacing ecosystem tokens
//     as org codes.
//
//  3. Word-SHAPE helpers: vowelRatio, isAcronymShaped (short, low-vowel, the
//     org-code shape: XYZ, ZORG, CNPG), looksLikeWord (a defensive
//     dead-fallback — the embedded floor makes it unreachable in practice).
//
// # Determinism / no-dependency discipline (REQ-24-9)
//
//   - The dictionary/allowlist sets are read-only package-level vars; the lazy EN
//     load uses sync.Once so it is computed at most once and never re-races.
//   - NO new dependency: stdlib bufio/os/strings/sync + go:embed only. The
//     embedded floor keeps behavior identical with or without a system wordlist;
//     the optional system list is merged additively at runtime.
package inspect

import (
	"bufio"
	"os"
	"strings"
	"sync"
)

// frDict — curated French infra-relevant generics. /usr/share/dict/words is the
// English wordlist on most systems, so French generics seen in real client repos
// (backapp-uat, portefeuille, …) must be supplied explicitly. A token in
// here is word-like → never auto-stripped as an org code.
var frDict = lexiconSet([]string{
	"interne", "externe", "recette", "production", "developpement",
	"application", "applications", "gestion", "serveur", "serveurs",
	"portefeuille", "client", "clients", "donnees", "donnee",
	"sauvegarde", "reseau", "securite", "utilisateur", "utilisateurs",
	"service", "services", "equipe", "equipes", "projet", "projets",
	"environnement", "preproduction", "qualification", "homologation",
	"recettage", "integration", "deploiement", "infrastructure",
	"plateforme", "passerelle", "noeud", "noeuds", "grappe", "amont",
	"aval", "interface", "frontal", "frontale", "dorsal", "moteur",
	"base", "bases", "fichier", "fichiers", "dossier", "annuaire",
	"comptable", "comptabilite", "facture", "facturation", "paiement",
	"commande", "commandes", "stock", "stocks", "livraison",
	"metier", "metiers", "outil", "outils", "atelier",
	"central", "centrale", "principal", "secondaire", "public", "prive",
	"supervision", "ordonnanceur", "sauvegardes", "restauration",
	"archivage", "journalisation", "mensuel", "quotidien", "hebdomadaire",
	"annuel", "temporaire", "nouveau", "ancien", "courant", "essai",
})

// ecosystemAllow — the ecosystem ALLOWLIST subset needed for namespace
// disposition (REQ-24-5) and to avoid mis-surfacing ecosystem tokens as org
// codes. These are PUBLIC, generic, never org-specific: CNCF / popular projects,
// K8s well-known names + structural markers, cloud-provider vocab, region/zone
// codes, and env/convention words. Curated + static, no runtime network
// dependency. (Subset of the spike's `ecosystem` list; the code/runtime-generics
// arm of that list is already covered by codeNoiseRoots.)
var ecosystemAllow = lexiconSet([]string{
	// --- CNCF / popular projects ---
	"argocd", "argo", "argo-cd", "argocd-system", "fluxcd", "flux",
	"cert-manager", "certmanager", "cloudnative-pg", "cloudnative", "cnpg",
	"cnpg-system", "cilium", "istio", "linkerd", "envoy", "contour",
	// NOTE: "acme" (the ACME-protocol / public-CA token in the spike's ecosystem
	// list) is DELIBERATELY OMITTED here. In Lethe's test+fixture convention
	// (CLAUDE.md) "acme" is the canonical SYNTHETIC ORG fingerprint and is a
	// designated leak-regression sentinel (classify_test.go::TestClassifier_AcmeLeak)
	// that MUST always be a RENAME, never KEEP. Allowlisting it would silently keep
	// an org namespace (acme-service-prod) — a recall leak. ACME-protocol KEEP
	// intent is served by cert-manager/letsencrypt/zerossl/digicert instead.
	"letsencrypt", "zerossl", "digicert",
	"prometheus", "loki", "mimir", "tempo", "grafana", "alloy", "thanos",
	"victoria", "victoriametrics", "victorialogs", "cortex", "pyroscope",
	"beyla", "promtail", "pushgateway", "alertmanager", "exporter",
	"fluentd", "fluentbit", "fluent-bit", "fluent", "vector",
	"otel", "opentelemetry", "collector", "jaeger", "kiali", "zipkin",
	"harbor", "vault", "consul", "etcd", "coredns", "kubedns",
	"calico", "flannel", "weave", "metallb", "kube-vip", "kubevip",
	"nginx", "ingress-nginx", "traefik", "haproxy", "apisix", "kong",
	"externaldns", "external-dns", "external-secrets", "externalsecrets",
	"eso", "kyverno", "opa", "gatekeeper", "falco", "tetragon",
	"velero", "rook", "ceph", "longhorn", "openebs", "minio",
	"redis", "valkey", "postgres", "postgresql", "pgbouncer", "patroni",
	"mariadb", "mysql", "mongodb", "mongo", "cassandra", "scylla",
	"kafka", "rabbitmq", "nats", "pulsar", "zookeeper",
	"elasticsearch", "opensearch", "kibana", "logstash",
	"keycloak", "dex", "oauth2-proxy", "authelia", "authentik",
	"sealed-secrets", "sealedsecrets", "reloader", "stakater",
	"kubernetes", "kube", "k8s", "helm", "kustomize", "kubectl",
	"kubeadm", "kubelet", "containerd", "cri-o", "crio", "runc",
	"docker", "podman", "buildah", "skopeo", "kaniko", "buildkit",
	"renovate", "dependabot", "tekton", "jenkins", "gitlab", "github",
	"sonarqube", "nexus", "artifactory", "registry",

	// --- CNCF Landscape (Apache-2.0) graduated/incubating projects + WikiSER ---
	// Curated from the CNCF Landscape (Apache-2.0) + WikiSER (Apache-2.0). These
	// are public, generic, never org-specific. Hyphenated names list BOTH the
	// whole value AND its sub-word segments, because the tokenizer splits on '-'
	// (mirrors the existing cloudnative-pg / cloudnative / cnpg handling above).
	"flux2", "fluxcd", "keda", "knative", "crossplane", "karpenter",
	"cluster-autoscaler", "autoscaler", "dapr", "emissary", "emissary-ingress",
	"trivy", "trivy-operator", "kubevela", "vela", "opencost",
	"opentelemetry-operator", "opentelemetry-collector", "telemetry",
	"cert-manager-webhook", "kubevirt", "virt", "metal3", "metal",
	"submariner", "antrea", "kube-router", "multus", "whereabouts",
	"spiffe", "spire", "in-toto", "cosign", "rekor", "fulcio", "sigstore",
	"notary", "notation", "connaisseur", "kubescape", "starboard",
	"keptn", "argo-rollouts", "rollouts", "argo-workflows", "argo-events",
	"workflows", "events", "litmus", "litmuschaos", "chaos-mesh", "chaosmesh",
	"chaos", "mesh", "kuma", "kumactl", "open-policy-agent", "policy",
	"cloudevents", "serverless", "openfaas", "fission", "kubeless", "openwhisk",
	"kubeedge", "edge", "akri", "openyurt", "yurt", "superedge",
	"cdk8s", "pulumi", "terraform", "terragrunt", "opentofu", "tofu",
	"ansible", "puppet", "chef", "saltstack", "salt", "packer", "vagrant",
	"cluster-api", "capi", "clusterctl", "kubespray", "kops", "rke", "rke2",
	"k3s", "k3d", "kind", "minikube", "microk8s", "talos", "rancher",
	"portainer", "lens", "octant", "k9s", "kubeshark",
	"goldilocks", "vpa", "hpa", "descheduler", "kube-bench", "kube-hunter",
	"polaris", "popeye", "kubent", "pluto", "nova", "reckoner",
	"flagger", "skooner", "headlamp", "kubeview", "kubelogin", "kubeseal",
	"capsule", "kamaji", "vcluster", "loft", "devspace", "tilt", "skaffold",
	"telepresence", "okteto", "garden", "werf", "jsonnet", "tanka", "ksonnet",
	"timoni", "cue", "carvel", "ytt", "kapp", "imgpkg", "kbld", "vendir",
	"backstage", "port", "humanitec", "score", "kratix",
	"meshery", "openservicemesh", "osm", "ngrok", "inlets",
	"cloudnative-coredns", "nodelocaldns", "kube-dns", "nodelocal",
	"longhorn-system", "rook-ceph", "openebs-system", "democratic-csi", "csi",
	"topolvm", "piraeus", "linstor", "directpv", "garage", "seaweedfs",
	"cnpg-controller", "stackgres", "percona", "crunchy", "crunchydata",
	"zalando", "spilo", "timescale", "timescaledb", "yugabyte", "yugabytedb",
	"cockroach", "cockroachdb", "tidb", "tikv", "vitess", "planetscale",
	"dragonfly", "keydb", "memcached-operator", "kafka-operator", "strimzi",
	"redpanda", "warpstream", "benthos", "vald", "milvus", "qdrant", "weaviate",
	"chroma", "pinecone", "pgvector", "lancedb",

	// --- expanded cloud / SDK roots (CNCF Landscape + WikiSER, Apache-2.0) ---
	"aws-sdk", "boto", "boto3", "botocore", "awscli", "cdk", "sam", "amplify",
	"gcloud", "gsutil", "firebase", "bigquery", "spanner", "pubsub", "dataflow",
	"cloudrun", "cloudfunctions", "appengine", "anthos", "gke-autopilot",
	"az", "azcli", "bicep", "arm", "aks-engine", "cosmosdb", "cosmos",
	"servicebus", "eventhub", "functions", "appservice", "synapse",
	"cloudflare", "wrangler", "workers", "fastly", "akamai", "netlify",
	"vercel", "render", "railway", "flyio", "heroku", "platformsh",
	"digitalocean-cli", "doctl", "linode-cli", "vultr-cli", "hcloud",
	"kube-system", "kube-public", "kube-node-lease", "default",
	"ingress", "egress", "controller", "manager", "operator", "webhook",
	"scheduler", "apiserver", "api-server", "kube-apiserver",
	"controller-manager", "kube-controller-manager", "kube-proxy", "proxy",
	"gateway", "headless", "gossip", "ring", "memberlist",
	"distributor", "ingester", "querier", "query", "query-frontend",
	"frontend", "compactor", "ruler", "store", "store-gateway",
	"index-gateway", "memcached", "agent", "server",
	"service", "svc", "cluster", "local", "http", "https", "grpc",
	"tcp", "udp", "api", "app", "apps", "route", "router", "system",
	"monitoring", "observability", "logging", "metrics", "logs", "traces",
	"profiles", "namespace", "node", "pod", "deployment", "statefulset",
	"daemonset", "replicaset", "configmap", "secret", "pvc", "pv",
	"serviceaccount", "rbac", "clusterrole", "role", "binding",
	"tls", "cert", "certificate", "ca", "issuer", "clusterissuer",
	"backend", "read", "write", "single", "binary", "index", "chunks",
	"overrides", "distributed", "microservices", "single-binary",
	"openshift", "ocp", "api-int", "internal", "core", "platform",

	// --- Cloud-provider vocab ---
	"aws", "gcp", "azure", "gce", "scaleway", "scw", "ovh", "ovhcloud",
	"exoscale", "hetzner", "digitalocean", "linode", "vultr",
	"cloud", "s3", "gcs", "blob", "ec2", "rds", "elb", "alb", "nlb",
	"eks", "gke", "aks", "doks", "lke", "ecr", "gcr", "acr",
	"lambda", "fargate", "cloudfront", "route53", "cloudwatch",

	// --- Region / zone codes (cloud-provider, public, generic) ---
	"fr-par", "fr-par-1", "fr-par-2", "nl-ams", "pl-waw",
	"eu-west-1", "eu-west-2", "eu-west-3", "eu-central-1", "eu-north-1",
	"eu-south-1", "us-east-1", "us-east-2", "us-west-1", "us-west-2",
	"ap-south-1", "ap-southeast-1", "ap-southeast-2", "ap-northeast-1",
	"ca-central-1", "sa-east-1",
	"europe-west1", "europe-west3", "europe-west4", "us-central1",
	"par", "ams", "waw", "fra", "zrh", "gva", "cdg",
	// exoscale-style region codes seen in real fixtures (at-vie-2, ch-gva-2).
	"at-vie-1", "at-vie-2", "ch-gva-2", "ch-dk-2", "de-fra-1", "de-muc-1",
	"bg-sof-1",
	// region-code prefixes (cloud providers split codes on '-': fr-par, nl-ams).
	"fr", "nl", "pl", "eu", "us", "ap", "ca", "sa", "europe", "asia",
	"west", "east", "north", "south", "central", "northeast", "southeast",
	"at", "ch", "de", "bg", "vie", "sof", "muc", "dk",

	// --- env / convention words ---
	"prod", "production", "staging", "stage", "preprod", "pre-prod", "ppr",
	"dev", "develop", "development", "qa", "uat", "test", "integration",
	"int", "rec", "recette", "qual", "sandbox", "demo", "admin",

	// umbrella stack acronyms — public, generic.
	"lgtm", "elk", "tig", "cncf",
})

// --- EN dictionary (embedded floor + optional additive system merge) --------

var (
	enDict     = map[string]struct{}{}
	enDictOnce sync.Once
	enDictOK   bool
)

// systemWordlistPath is the OPTIONAL system EN wordlist merged ADDITIVELY on
// top of the embedded floor. Hoisted to a package-level var (quick-260612-hyz
// FIX 2a) so tests can exercise buildENDict against a nonexistent path
// (simulated container absence) despite the sync.Once production wrapper.
var systemWordlistPath = "/usr/share/dict/words"

// loadENDict populates enDict at most once: the embedded wordlist floor is
// ALWAYS present (lexicon_embed.go), then the optional system wordlist is
// merged additively when readable. enDictOK is therefore always true in
// practice — the embedded floor guarantees a populated dict, so behavior is
// identical with or without a system wordlist (the old "absent → word-shape
// fallback" degradation is gone, REQ-24-9 updated contract).
func loadENDict() {
	enDictOnce.Do(func() {
		enDict = buildENDict(systemWordlistPath)
		enDictOK = len(enDict) > 0
	})
}

// buildENDict is the testable inner loader: it returns a fresh EN dict seeded
// from the embedded floor, with the wordlist at path merged additively when
// readable (absence is NOT an error — the floor already guarantees coverage).
func buildENDict(path string) map[string]struct{} {
	dict := make(map[string]struct{}, 140000)

	// 1. The embedded public-domain floor — always present.
	sc := bufio.NewScanner(strings.NewReader(embeddedENWords))
	for sc.Scan() {
		w := strings.ToLower(strings.TrimSpace(sc.Text()))
		if w != "" {
			dict[w] = struct{}{}
		}
	}

	// 2. Additive merge of the optional system wordlist (richer on dev machines:
	//    capitalized proper nouns, words outside the 3-10 char filter band).
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		fsc := bufio.NewScanner(f)
		for fsc.Scan() {
			w := strings.ToLower(strings.TrimSpace(fsc.Text()))
			if w != "" {
				dict[w] = struct{}{}
			}
		}
	}
	return dict
}

// isDictWord reports whether lt (already lowercased by the caller convention) is
// a natural-language word: curated FR, OR EN (embedded floor + optional system
// merge). The second return value names the source ("fr" / "en" / "shape") for
// explainability.
//
// A word-like token is NEVER auto-stripped as an org code (REQ-24-4: a real word
// is at most AMBIGUOUS, never a confident structured-org-code surfacing).
func isDictWord(lt string) (bool, string) {
	loadENDict()
	if ok, src := dictWordIn(enDict, lt); ok {
		return true, src
	}
	// Defensive dead-fallback: the embedded floor guarantees enDictOK==true, so
	// this branch is unreachable in practice (kept for the degenerate case of a
	// corrupted/empty embed — REQ-24-9 historical contract).
	if !enDictOK && looksLikeWord(lt) {
		return true, "shape"
	}
	return false, ""
}

// dictWordIn is the pure lookup behind isDictWord, parameterized on the EN dict
// so tests can run it against a floor-only dict (simulated container absence).
//
// Plural fallback: web2-style wordlists carry almost no plural forms ("tag" but
// not "tags"), so a trailing-s token whose SINGULAR is a dict word is treated
// as word-like too (tags, graphs, clusters — quick-260612-hyz FIX 2a). This
// only widens dictionary REJECTION of noise; an org acronym is never a dict
// singular, so recall is preserved.
func dictWordIn(en map[string]struct{}, lt string) (bool, string) {
	if _, ok := frDict[lt]; ok {
		return true, "fr"
	}
	if _, ok := en[lt]; ok {
		return true, "en"
	}
	if n := len(lt); n >= 4 && strings.HasSuffix(lt, "s") {
		sing := lt[:n-1]
		if _, ok := frDict[sing]; ok {
			return true, "fr"
		}
		if _, ok := en[sing]; ok {
			return true, "en"
		}
	}
	return false, ""
}

// --- word-shape helpers ------------------------------------------------------

// vowelRatio returns the fraction of vowels (a/e/i/o/u/y) in s.
func vowelRatio(s string) float64 {
	if s == "" {
		return 0
	}
	v := 0
	for _, r := range s {
		switch r {
		case 'a', 'e', 'i', 'o', 'u', 'y':
			v++
		}
	}
	return float64(v) / float64(len(s))
}

// isAcronymShaped reports whether lt has the shape of an org/resource code:
// short (≤6), low vowel ratio, not all-numeric. These are the org-identifier
// candidates the structured-naming + repeated-token arms surface (xyz, zorg,
// cnpg, scw, c1de). A short token carrying a digit is also identifier-ish.
func isAcronymShaped(lt string) bool {
	if len(lt) == 0 || len(lt) > 6 {
		return false
	}
	if isNumericOnly(lt) {
		return false
	}
	hasDigit := strings.ContainsAny(lt, "0123456789")
	if hasDigit && len(lt) <= 5 {
		return true
	}
	return vowelRatio(lt) <= 0.34 // ≤1 vowel in 3 — zorg(0), cnpg(0), xyz(0)
}

// looksLikeWord is the historical no-wordlist word-likeness fallback. Since the
// embedded EN floor (lexicon_embed.go) guarantees a populated dict, this is a
// defensive DEAD fallback — unreachable in practice, kept only for the
// degenerate corrupted/empty-embed case. A token long enough with a balanced
// vowel ratio and no digits is treated as word-like.
func looksLikeWord(lt string) bool {
	if len(lt) < 4 {
		return false
	}
	vr := vowelRatio(lt)
	return vr >= 0.30 && vr <= 0.70 && !strings.ContainsAny(lt, "0123456789")
}

// lexiconSet builds a lowercased set from a word slice (the spike's toSet).
func lexiconSet(words []string) map[string]struct{} {
	m := make(map[string]struct{}, len(words))
	for _, w := range words {
		m[strings.ToLower(w)] = struct{}{}
	}
	return m
}
