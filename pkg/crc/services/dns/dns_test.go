package dns

import (
	"testing"

	"github.com/Masterminds/semver/v3"
	"github.com/crc-org/crc/v2/pkg/crc/machine/bundle"
	"github.com/crc-org/crc/v2/pkg/crc/services"
	"github.com/stretchr/testify/assert"
)

func TestGetApplicableHostnames(t *testing.T) {
	// Given
	bundleMetadata := services.ServicePostStartConfig{
		BundleMetadata: bundle.CrcBundleInfo{
			ClusterInfo: bundle.ClusterInfo{
				OpenShiftVersion:  semver.MustParse("4.6.1"),
				ClusterName:       "crc",
				BaseDomain:        "testing",
				AppsDomain:        "apps.crc.testing",
				SSHPrivateKeyFile: "id_ecdsa_crc",
				KubeConfig:        "kubeconfig",
			},
		},
	}
	// When
	hostnames := getApplicableHostnames(bundleMetadata)
	// Then
	assert.Equal(t, []string{
		"api.crc.testing",
		"host.crc.testing",
		"oauth-openshift.apps.crc.testing",
		"console-openshift-console.apps.crc.testing",
		"downloads-openshift-console.apps.crc.testing",
		"canary-openshift-ingress-canary.apps.crc.testing",
		"default-route-openshift-image-registry.apps.crc.testing",
	}, hostnames)
}

func TestDnsmasqConfig(t *testing.T) {
	for _, appsDomain := range []string{"apps-crc.testing", "apps.crc.testing"} {
		config, err := createDNSConfigFile(dnsmasqConfFileValues{
			BaseDomain:  "testing",
			ClusterName: "crc",
			Hostname:    "crc",
			IP:          "192.168.130.11",
			AppsDomain:  appsDomain,
			InternalIP:  "192.168.126.11",
		}, dnsmasqConfTemplate)
		assert.NoError(t, err)
		// dnsmasq 2.85 answers AAAA queries for the apps domain with NXDOMAIN
		// if its local= line comes before its address= line
		assert.Equal(t, `listen-address=192.168.130.11
expand-hosts
log-queries
local=/crc.testing/
domain=crc.testing
address=/`+appsDomain+`/192.168.130.11
local=/`+appsDomain+`/
address=/api.crc.testing/192.168.130.11
address=/api-int.crc.testing/192.168.130.11
address=/crc.crc.testing/192.168.126.11
`, config)
	}
}
