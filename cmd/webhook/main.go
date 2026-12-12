/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/urfave/cli/v2"

	admissionv1 "k8s.io/api/admission/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	nvapi "sigs.k8s.io/dra-driver-nvidia-gpu/api/nvidia.com/resource/v1beta1"
	"sigs.k8s.io/dra-driver-nvidia-gpu/pkg/flags"
)

const (
	DriverName              = "gpu.nvidia.com"
	ComputeDomainDriverName = "compute-domain.nvidia.com"
	// AdminDeviceClassName is the DeviceClass of the admin device that the GPU
	// kubelet plugin advertises on each node.
	AdminDeviceClassName = "admin.gpu.nvidia.com"
)

type Flags struct {
	loggingConfig     *flags.LoggingConfig
	featureGateConfig *flags.FeatureGateConfig

	certFile             string
	keyFile              string
	port                 int
	namespace            string
	additionalNamespaces cli.StringSlice
}

// daemonNamespaces lists where ComputeDomainDaemonConfig is allowed.
// Empty disables the check.
var daemonNamespaces []string

func main() {
	if err := newApp().Run(os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func newApp() *cli.App {
	flags := &Flags{
		loggingConfig:     flags.NewLoggingConfig(),
		featureGateConfig: flags.NewFeatureGateConfig(),
	}
	cliFlags := []cli.Flag{
		&cli.StringFlag{
			Name:        "tls-cert-file",
			Usage:       "File containing the default x509 Certificate for HTTPS. (CA cert, if any, concatenated after server cert).",
			Destination: &flags.certFile,
			Required:    true,
		},
		&cli.StringFlag{
			Name:        "tls-private-key-file",
			Usage:       "File containing the default x509 private key matching --tls-cert-file.",
			Destination: &flags.keyFile,
			Required:    true,
		},
		&cli.IntFlag{
			Name:        "port",
			Usage:       "Secure port that the webhook listens on",
			Value:       443,
			Destination: &flags.port,
		},
	}
	cliFlags = append(cliFlags,
		&cli.StringFlag{
			Name:        "namespace",
			Usage:       "The namespace of the pod this webhook is running in, set through the downward API. Empty allows ComputeDomainDaemonConfig in any namespace.",
			Destination: &flags.namespace,
			EnvVars:     []string{"NAMESPACE"},
		},
		&cli.StringSliceFlag{
			Name:        "additional-namespaces",
			Usage:       "Additional namespaces where the driver can manage resources.",
			Destination: &flags.additionalNamespaces,
			EnvVars:     []string{"ADDITIONAL_NAMESPACES"},
		},
	)
	cliFlags = append(cliFlags, flags.loggingConfig.Flags()...)
	cliFlags = append(cliFlags, flags.featureGateConfig.Flags()...)

	app := &cli.App{
		Name:            "webhook",
		Usage:           "webhook implements a validating admission webhook complementing a DRA driver plugin.",
		ArgsUsage:       " ",
		HideHelpCommand: true,
		Flags:           cliFlags,
		Before: func(c *cli.Context) error {
			if c.Args().Len() > 0 {
				return fmt.Errorf("arguments not supported: %v", c.Args().Slice())
			}
			return flags.loggingConfig.Apply()
		},
		Action: func(c *cli.Context) error {
			if flags.namespace != "" {
				daemonNamespaces = []string{flags.namespace}
				for _, ns := range flags.additionalNamespaces.Value() {
					daemonNamespaces = append(daemonNamespaces, strings.TrimSpace(ns))
				}
			}
			server := &http.Server{
				Handler: newMux(),
				Addr:    fmt.Sprintf(":%d", flags.port),
			}
			klog.Info("starting webhook server on", server.Addr)
			return server.ListenAndServeTLS(flags.certFile, flags.keyFile)
		},
	}

	return app
}

func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/validate-resource-claim-parameters", serveResourceClaim)
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, req *http.Request) {
		_, err := w.Write([]byte("ok"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	})
	return mux
}

func serveResourceClaim(w http.ResponseWriter, r *http.Request) {
	serve(w, r, admitResourceClaimParameters)
}

// serve handles the http portion of a request prior to handing to an admit
// function.
func serve(w http.ResponseWriter, r *http.Request, admit func(admissionv1.AdmissionReview) *admissionv1.AdmissionResponse) {
	var body []byte
	if r.Body != nil {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			klog.Error(err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		body = data
	}

	// verify the content type is accurate
	contentType := r.Header.Get("Content-Type")
	if contentType != "application/json" {
		msg := fmt.Sprintf("contentType=%s, expected application/json", contentType)
		klog.Error(msg)
		http.Error(w, msg, http.StatusUnsupportedMediaType)
		return
	}

	klog.V(6).Infof("handling request: %s", body)

	requestedAdmissionReview, err := readAdmissionReview(body)
	if err != nil {
		msg := fmt.Sprintf("failed to read AdmissionReview from request body: %v", err)
		klog.Error(msg)
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	responseAdmissionReview := &admissionv1.AdmissionReview{}
	responseAdmissionReview.SetGroupVersionKind(requestedAdmissionReview.GroupVersionKind())
	responseAdmissionReview.Response = admit(*requestedAdmissionReview)
	responseAdmissionReview.Response.UID = requestedAdmissionReview.Request.UID

	klog.V(6).Infof("sending response: %v", responseAdmissionReview)
	respBytes, err := json.Marshal(responseAdmissionReview)
	if err != nil {
		klog.Error(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(respBytes); err != nil {
		klog.Error(err)
	}
}

func readAdmissionReview(data []byte) (*admissionv1.AdmissionReview, error) {
	deserializer := codecs.UniversalDeserializer()
	obj, gvk, err := deserializer.Decode(data, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("request could not be decoded: %w", err)
	}

	if *gvk != admissionv1.SchemeGroupVersion.WithKind("AdmissionReview") {
		return nil, fmt.Errorf("unsupported group version kind: %v", gvk)
	}

	requestedAdmissionReview, ok := obj.(*admissionv1.AdmissionReview)
	if !ok {
		return nil, fmt.Errorf("expected v1.AdmissionReview but got: %T", obj)
	}

	return requestedAdmissionReview, nil
}

// admitResourceClaimParameters accepts both ResourceClaims and ResourceClaimTemplates and validates their
// opaque device configuration parameters for both gpu and compute-domain drivers.
func admitResourceClaimParameters(ar admissionv1.AdmissionReview) *admissionv1.AdmissionResponse {
	klog.V(6).Info("admitting resource claim parameters")

	var deviceRequests []resourceapi.DeviceRequest
	var deviceConfigs []resourceapi.DeviceClaimConfiguration
	var specPath string

	switch ar.Request.Resource {
	case resourceClaimResourceV1, resourceClaimResourceV1Beta1, resourceClaimResourceV1Beta2:
		claim, err := extractResourceClaim(ar)
		if err != nil {
			klog.Error(err)
			return &admissionv1.AdmissionResponse{
				Result: &metav1.Status{
					Message: err.Error(),
					Reason:  metav1.StatusReasonBadRequest,
				},
			}
		}
		deviceRequests = claim.Spec.Devices.Requests
		deviceConfigs = claim.Spec.Devices.Config
		specPath = "spec"
	case resourceClaimTemplateResourceV1, resourceClaimTemplateResourceV1Beta1, resourceClaimTemplateResourceV1Beta2:
		claimTemplate, err := extractResourceClaimTemplate(ar)
		if err != nil {
			klog.Error(err)
			return &admissionv1.AdmissionResponse{
				Result: &metav1.Status{
					Message: err.Error(),
					Reason:  metav1.StatusReasonBadRequest,
				},
			}
		}
		deviceRequests = claimTemplate.Spec.Spec.Devices.Requests
		deviceConfigs = claimTemplate.Spec.Spec.Devices.Config
		specPath = "spec.spec"
	default:
		msg := fmt.Sprintf("expected resource to be one of the supported versions for resourceclaims or resourceclaimtemplates, got %s", ar.Request.Resource)
		klog.Error(msg)
		return &admissionv1.AdmissionResponse{
			Result: &metav1.Status{
				Message: msg,
				Reason:  metav1.StatusReasonBadRequest,
			},
		}
	}

	if errs := validateAdminDeviceClassRequests(deviceRequests, specPath); len(errs) > 0 {
		var errMsgs []string
		for _, err := range errs {
			errMsgs = append(errMsgs, err.Error())
		}
		msg := fmt.Sprintf("%d requests failed to validate: %s", len(errs), strings.Join(errMsgs, "; "))
		klog.Error(msg)
		return &admissionv1.AdmissionResponse{
			Result: &metav1.Status{
				Message: msg,
				Reason:  metav1.StatusReasonInvalid,
			},
		}
	}

	var errs []error
	for configIndex, config := range deviceConfigs {
		if config.Opaque == nil ||
			(config.Opaque.Driver != DriverName && config.Opaque.Driver != ComputeDomainDriverName) {
			continue
		}

		fieldPath := fmt.Sprintf("%s.devices.config[%d].opaque.parameters", specPath, configIndex)
		// Strict-decode: do not allow for users to provide unknown fields.
		decodedConfig, err := runtime.Decode(nvapi.StrictDecoder, config.Opaque.Parameters.Raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("error decoding object at %s: %w", fieldPath, err))
			continue
		}

		// Cast the opaque config to a nvapi.Interface type and validate it
		var configInterface nvapi.Interface
		switch castConfig := decodedConfig.(type) {
		case *nvapi.GpuConfig:
			configInterface = castConfig
		case *nvapi.MigDeviceConfig:
			configInterface = castConfig
		case *nvapi.VfioDeviceConfig:
			configInterface = castConfig
		case *nvapi.LocalIPCConfig:
			configInterface = castConfig
		case *nvapi.ComputeDomainChannelConfig:
			configInterface = castConfig
		case *nvapi.ComputeDomainDaemonConfig:
			// Claim and template specs are immutable, so only CREATE needs the check.
			// Checking UPDATE would block finalizer removal on existing claims.
			if ar.Request.Operation == admissionv1.Create && len(daemonNamespaces) > 0 && !slices.Contains(daemonNamespaces, ar.Request.Namespace) {
				errs = append(errs, fmt.Errorf("object at %s: ComputeDomainDaemonConfig not allowed in namespace %q", fieldPath, ar.Request.Namespace))
				continue
			}
			configInterface = castConfig
		default:
			errs = append(errs, fmt.Errorf("expected a recognized configuration type at %s but got: %T", fieldPath, decodedConfig))
			continue
		}

		// LocalIPCConfig is claim-scoped, but Requests is outside the opaque
		// object and cannot be checked by LocalIPCConfig.Validate.
		if _, ok := decodedConfig.(*nvapi.LocalIPCConfig); ok && len(config.Requests) != 0 {
			requestsPath := fmt.Sprintf("%s.devices.config[%d].requests", specPath, configIndex)
			errs = append(errs, fmt.Errorf("local IPC config at %s must not select individual requests", requestsPath))
			continue
		}

		// Normalize the config to set any implied defaults
		if err := configInterface.Normalize(); err != nil {
			errs = append(errs, fmt.Errorf("error normalizing config at %s: %w", fieldPath, err))
			continue
		}

		// Validate the config to ensure its integrity
		if err := configInterface.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("object at %s is invalid: %w", fieldPath, err))
		}
	}

	if len(errs) > 0 {
		var errMsgs []string
		for _, err := range errs {
			errMsgs = append(errMsgs, err.Error())
		}
		msg := fmt.Sprintf("%d configs failed to validate: %s", len(errs), strings.Join(errMsgs, "; "))
		klog.Error(msg)
		return &admissionv1.AdmissionResponse{
			Result: &metav1.Status{
				Message: msg,
				Reason:  metav1.StatusReason(metav1.StatusReasonInvalid),
			},
		}
	}

	return &admissionv1.AdmissionResponse{
		Allowed: true,
	}
}

// validateAdminDeviceClassRequests rejects requests for the admin DeviceClass
// without admin access, because a DeviceClass cannot require admin access. The
// GPU kubelet plugin also rejects such a claim, but only when a pod that uses
// the claim starts. Subrequests cannot set admin access, so they cannot use the
// admin DeviceClass.
func validateAdminDeviceClassRequests(requests []resourceapi.DeviceRequest, specPath string) []error {
	var errs []error
	for i, request := range requests {
		requestPath := fmt.Sprintf("%s.devices.requests[%d]", specPath, i)
		if request.Exactly != nil && request.Exactly.DeviceClassName == AdminDeviceClassName && !ptr.Deref(request.Exactly.AdminAccess, false) {
			errs = append(errs, fmt.Errorf("request %q at %s uses DeviceClass %s without adminAccess", request.Name, requestPath, AdminDeviceClassName))
		}
		for j, subRequest := range request.FirstAvailable {
			if subRequest.DeviceClassName == AdminDeviceClassName {
				errs = append(errs, fmt.Errorf("subrequest %q at %s.firstAvailable[%d] uses DeviceClass %s, but subrequests cannot set adminAccess", subRequest.Name, requestPath, j, AdminDeviceClassName))
			}
		}
	}
	return errs
}
