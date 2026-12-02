package workload_renderer

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"

	tamossv1alpha1 "github.com/livewyer-ops/tamoss/operator/api/v1alpha1"
	"github.com/livewyer-ops/tamoss/operator/internal/controller/auth/authentik"
)

const (
	StorageBackendCredentialsFileName = "credentials.json"

	storageBackendCredentialsVolumeName = "storage-backend-credentials"
	storageBackendCredentialsMountPath  = "/run/tamoss/storage-backend-credentials"
)

func deploymentFor(
	tamoss *tamossv1alpha1.Tamoss,
	component string,
	spec tamossv1alpha1.WorkloadCommonSpec,
	image string,
	imagePullPolicy corev1.PullPolicy,
	command []string,
	env []corev1.EnvVar,
	envFrom []corev1.EnvFromSource,
	ports []corev1.ContainerPort,
) *appsv1.Deployment {
	replicas := spec.DesiredReplicaCount()
	podLabels := mergeStringMaps(labels(tamoss, component), spec.PodLabels)
	podAnnotations := mergeStringMaps(nil, spec.PodAnnotations)
	if tamoss.UsesS3WebIdentity() && tamoss.Spec.ServiceAccount.Create && (component == "api" || component == "worker") {
		annotations, _ := json.Marshal(tamoss.Spec.ServiceAccount.Annotations)
		podAnnotations = mergeStringMaps(podAnnotations, map[string]string{
			"tamoss.livewyer.io/workload-identity-hash": fmt.Sprintf("%x", sha256.Sum256(annotations)),
		})
	}
	container := corev1.Container{
		Name:            component,
		Image:           image,
		ImagePullPolicy: imagePullPolicy,
		Command:         command,
		Env:             env,
		EnvFrom:         envFrom,
		Ports:           ports,
		SecurityContext: spec.SecurityContext,
		Resources:       spec.Resources,
		VolumeMounts:    spec.VolumeMounts,
		LivenessProbe:   spec.LivenessProbe,
		ReadinessProbe:  spec.ReadinessProbe,
		StartupProbe:    spec.StartupProbe,
	}
	if spec.PreStopSleepSeconds != nil && *spec.PreStopSleepSeconds > 0 {
		container.Lifecycle = &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/bin/sh", "-c", fmt.Sprintf("sleep %d", *spec.PreStopSleepSeconds)},
				},
			},
		}
	}
	podSpec := corev1.PodSpec{
		ServiceAccountName: serviceAccountName(tamoss),
		ImagePullSecrets:   tamoss.Spec.ImagePullSecrets,
		SecurityContext:    spec.PodSecurityContext,
		Containers:         []corev1.Container{container},
		Volumes:            spec.Volumes,
		NodeSelector:       spec.NodeSelector,
		Tolerations:        spec.Tolerations,
		Affinity:           spec.Affinity,
	}
	if spec.TerminationGracePeriodSeconds != nil {
		podSpec.TerminationGracePeriodSeconds = spec.TerminationGracePeriodSeconds
	}
	if component == "api" || component == "worker" {
		podSpec = WithDatabaseTLS(podSpec, tamoss)
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tamoss.ResourceName(component),
			Namespace: tamoss.Namespace,
			Labels:    labels(tamoss, component),
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: selectorLabels(tamoss, component),
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      podLabels,
					Annotations: podAnnotations,
				},
				Spec: podSpec,
			},
		},
	}
	if !spec.Autoscaling.Enabled {
		deployment.Spec.Replicas = &replicas
	}
	return deployment
}

func backendEnv(tamoss *tamossv1alpha1.Tamoss) []corev1.EnvVar {
	db := tamoss.DBConnection()
	s3 := tamoss.S3Connection()
	env := []corev1.EnvVar{
		secretKeyEnv("POSTGRES_USER", db.Auth.ExistingSecret, db.Auth.SecretKeys.Username),
		secretKeyEnv("POSTGRES_PASSWORD", db.Auth.ExistingSecret, db.Auth.SecretKeys.Password),
		{Name: "TAMOSS_STORAGE_BACKEND_REGISTRATION_ENABLED", Value: "false"},
		{Name: "TAMOSS_STORAGE_BACKEND_CREDENTIALS_FILE", Value: StorageBackendCredentialsFilePath()},
	}
	if !tamoss.UsesS3WebIdentity() {
		env = append(env,
			secretKeyEnv("TAMOSS_S3_ACCESS_KEY", s3.Auth.ExistingSecret, s3.Auth.SecretKeys.AccessKey),
			secretKeyEnv("TAMOSS_S3_SECRET_KEY", s3.Auth.ExistingSecret, s3.Auth.SecretKeys.SecretKey),
		)
	}
	return env
}

func StorageBackendCredentialsSecretName(tamoss *tamossv1alpha1.Tamoss) string {
	return tamoss.ResourceName("storage-backend-credentials")
}

func StorageBackendCredentialsFilePath() string {
	return storageBackendCredentialsMountPath + "/" + StorageBackendCredentialsFileName
}

func withStorageBackendCredentialsVolume(spec tamossv1alpha1.WorkloadCommonSpec, tamoss *tamossv1alpha1.Tamoss) tamossv1alpha1.WorkloadCommonSpec {
	mode := int32(0o444)
	next := spec
	next.VolumeMounts = append([]corev1.VolumeMount{}, spec.VolumeMounts...)
	next.VolumeMounts = append(next.VolumeMounts, corev1.VolumeMount{
		Name:      storageBackendCredentialsVolumeName,
		MountPath: storageBackendCredentialsMountPath,
		ReadOnly:  true,
	})
	next.Volumes = append([]corev1.Volume{}, spec.Volumes...)
	next.Volumes = append(next.Volumes, corev1.Volume{
		Name: storageBackendCredentialsVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  StorageBackendCredentialsSecretName(tamoss),
				DefaultMode: &mode,
				Items: []corev1.KeyToPath{{
					Key:  StorageBackendCredentialsFileName,
					Path: StorageBackendCredentialsFileName,
					Mode: &mode,
				}},
			},
		},
	})
	return next
}

func authEnv(tamoss *tamossv1alpha1.Tamoss) []corev1.EnvVar {
	oauth2 := tamoss.Spec.Auth.OAuth2Config(tamoss.Namespace, tamoss.Name)
	trustForwardAuth := tamoss.Spec.Auth.TrustForwardAuthHeaders || forwardAuthEnabled(tamoss)
	env := []corev1.EnvVar{
		{Name: "TAMOSS_AUTH_REQUIRED", Value: fmt.Sprintf("%t", tamoss.Spec.Auth.RequiredForRuntime())},
		{Name: "TAMOSS_TRUST_FORWARD_AUTH_HEADERS", Value: fmt.Sprintf("%t", trustForwardAuth)},
		{Name: "TAMOSS_OAUTH2_ENABLED", Value: fmt.Sprintf("%t", oauth2.Enabled)},
		{Name: "TAMOSS_OAUTH2_ISSUER", Value: oauth2.Issuer},
		{Name: "TAMOSS_OAUTH2_JWKS_URI", Value: oauth2.JWKSURI},
		{Name: "TAMOSS_OAUTH2_AUDIENCE", Value: oauth2.Audience},
		{Name: "TAMOSS_OAUTH2_ALGORITHMS", Value: strings.Join(oauth2.Algorithms, ",")},
	}
	if forwardAuthEnabled(tamoss) {
		env = append(env,
			corev1.EnvVar{Name: "TAMOSS_FORWARD_AUTH_SHARED_SECRET_FILE", Value: ForwardAuthProofFilePath(ForwardAuthAPIProofSecretKey)},
			corev1.EnvVar{Name: "TAMOSS_FORWARD_AUTH_GROUP_BINDINGS", Value: forwardAuthGroupBindingsJSON(tamoss)},
		)
	}
	if tamoss.Spec.Auth.OAuth2AllowUnscopedFullAccess != nil {
		env = append(env, corev1.EnvVar{
			Name:  "TAMOSS_OAUTH2_ALLOW_UNSCOPED_FULL_ACCESS",
			Value: fmt.Sprintf("%t", tamoss.Spec.Auth.AllowsUnscopedOAuth2FullAccess()),
		})
	}
	return env
}

func secretKeyEnv(name, secretName, key string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: name,
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  key,
			},
		},
	}
}

// withWorkloadEnv appends workload env entries to the operator's env. It drops
// any name the operator sets to a value or lists in reserved, because
// Kubernetes keeps the last of duplicate names and an appended user entry
// would otherwise override a managed value such as TAMOSS_AUTH_REQUIRED. An
// operator entry with an empty value is a default with no typed field, so a
// workload entry replaces it.
func withWorkloadEnv(managed []corev1.EnvVar, env map[string]string, reserved ...string) []corev1.EnvVar {
	reservedNames := make(map[string]struct{}, len(managed)+len(reserved))
	for _, name := range reserved {
		reservedNames[name] = struct{}{}
	}
	for _, item := range managed {
		if item.Value != "" || item.ValueFrom != nil {
			reservedNames[item.Name] = struct{}{}
		}
	}
	vars := managed
	for _, key := range sortedEnv(env) {
		if _, reserved := reservedNames[key]; reserved {
			continue
		}
		replaced := false
		for i := range vars {
			if vars[i].Name == key {
				vars[i].Value = env[key]
				replaced = true
				break
			}
		}
		if !replaced {
			vars = append(vars, corev1.EnvVar{Name: key, Value: env[key]})
		}
	}
	return vars
}

// operatorSecretEnv lists the variables the operator delivers through envFrom
// Secrets it renders or generates. Env takes priority over envFrom, so these
// names must be reserved too.
func operatorSecretEnv(tamoss *tamossv1alpha1.Tamoss, includeAPIToken bool, includeOAuth2Creds bool) []string {
	var names []string
	for name, value := range renderSecrets(tamoss)[0].(*corev1.Secret).StringData {
		if value != "" {
			names = append(names, name)
		}
	}
	if includeAPIToken {
		names = append(names, "TAMOSS_API_TOKEN")
	}
	if includeOAuth2Creds {
		names = append(names, authentik.ClientIDEnvKey, authentik.ClientSecretEnvKey)
	}
	return names
}

// IgnoredWorkloadEnv lists the spec.<component>.env entries that the rendered
// Deployments do not carry with the requested value, as "component/NAME".
func IgnoredWorkloadEnv(tamoss *tamossv1alpha1.Tamoss, objects []client.Object) []string {
	requested := map[string]map[string]string{
		tamoss.ResourceName("api"):     tamoss.Spec.API.Env,
		tamoss.ResourceName("worker"):  tamoss.Spec.Worker.Env,
		tamoss.ResourceName("ui"):      tamoss.Spec.UI.Env,
		tamoss.ResourceName("console"): tamoss.Spec.Console.Env,
	}
	var ignored []string
	for _, object := range objects {
		deployment, ok := object.(*appsv1.Deployment)
		if !ok || len(requested[deployment.Name]) == 0 {
			continue
		}
		rendered := map[string]corev1.EnvVar{}
		for _, container := range deployment.Spec.Template.Spec.Containers {
			for _, item := range container.Env {
				rendered[item.Name] = item
			}
		}
		component := deployment.Spec.Template.Spec.Containers[0].Name
		for _, name := range sortedEnv(requested[deployment.Name]) {
			if got, ok := rendered[name]; !ok || got.ValueFrom != nil || got.Value != requested[deployment.Name][name] {
				ignored = append(ignored, component+"/"+name)
			}
		}
	}
	return ignored
}

func envFromSecrets(tamoss *tamossv1alpha1.Tamoss, includeAPIToken bool, includeCNPGApp bool, includeRustFSCreds bool, oauth2CredsSecret string, extra []corev1.EnvFromSource) []corev1.EnvFromSource {
	envFrom := []corev1.EnvFromSource{{
		SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: tamoss.ResourceName("backends")},
		},
	}}
	if includeCNPGApp {
		envFrom = append(envFrom, corev1.EnvFromSource{
			SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: tamoss.DBConnection().Auth.ExistingSecret},
			},
		})
	}
	if includeRustFSCreds {
		envFrom = append(envFrom, corev1.EnvFromSource{
			SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: tamoss.S3Connection().Auth.ExistingSecret},
			},
		})
	}
	if includeAPIToken {
		envFrom = append(envFrom, corev1.EnvFromSource{
			SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: tamoss.ResourceName("api-token")},
			},
		})
	}
	if oauth2CredsSecret != "" {
		envFrom = append(envFrom, corev1.EnvFromSource{
			SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: oauth2CredsSecret},
			},
		})
	}
	return append(envFrom, extra...)
}

func oauth2CredentialsSecretName(tamoss *tamossv1alpha1.Tamoss) string {
	switch tamoss.Spec.Auth.Provider() {
	case tamossv1alpha1.AuthProvidedByAuthentikBlueprints:
		return tamoss.OAuth2CredentialsSecretName()
	case tamossv1alpha1.AuthProvidedByExternal:
		return tamoss.Spec.Auth.OAuth2Config(tamoss.Namespace, tamoss.Name).ClientCredentialsSecret.ExistingSecret
	default:
		return ""
	}
}
