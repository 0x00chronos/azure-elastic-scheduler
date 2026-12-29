package azurevm

import (
	"context"
	"encoding/json"
	"github.com/0x00chronos/azure-elastic-scheduler/pkg/config"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
)

func TestManagedImagePreflightRejectsUnsupportedImages(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"Windows", strings.Replace(managedImage, `"Linux"`, `"Windows"`, 1), "generalized Linux"},
		{"specialized", strings.Replace(managedImage, `"Generalized"`, `"Specialized"`, 1), "generalized Linux"},
		{"oversized OS", strings.Replace(managedImage, `"diskSizeGB":32`, `"diskSizeGB":128`, 1), "at least image size 128"},
		{"wrong region", strings.Replace(managedImage, `"eastus"`, `"westus"`, 1), "location must equal"},
		{"missing metadata", `{"location":"eastus","properties":{}}`, "metadata is missing"},
		{"embedded data disks", `{"location":"eastus","properties":{"storageProfile":{"osDisk":{"osType":"Linux","osState":"Generalized","diskSizeGB":32},"dataDisks":[{"lun":0}]}}}`, "containing data disks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := createSteps()[:2]
			steps[1].body = tc.body
			service, records := mockedService(t, steps)
			_, err := service.Create(context.Background(), testConfig(), testMaterial(t))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			for _, r := range *records {
				if r.method != "GET" {
					t.Fatal("invalid image must not cause any writes")
				}
			}
		})
	}
}

const galleryDefinition = `{"properties":{"osType":"Linux","osState":"Generalized"}}`
const galleryVersion = `{"properties":{"storageProfile":{"osDiskImage":{"sizeInGB":32}}}}`

func TestGalleryImagePreflightReadsDefinitionAndExplicitVersion(t *testing.T) {
	c := testConfig()
	c.VM.ImageID = "/subscriptions/" + testSubscription + "/resourceGroups/rg-images/providers/Microsoft.Compute/galleries/workers/images/linux/versions/1.2.3"
	service, records := mockedService(t, []restStep{
		{method: "GET", path: "/galleries/workers/images/linux", code: 200, body: galleryDefinition},
		{method: "GET", path: "/galleries/workers/images/linux/versions/1.2.3", code: 200, body: galleryVersion},
	})
	if err := service.checkImage(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if len(*records) != 2 {
		t.Fatalf("want definition and version reads, got %d", len(*records))
	}
}

func TestGalleryImagePreflightRejectsUnsupportedMetadata(t *testing.T) {
	for _, tc := range []struct{ name, definition, version, want string }{
		{"specialized", strings.Replace(galleryDefinition, `"Generalized"`, `"Specialized"`, 1), "", "generalized Linux"},
		{"Windows", strings.Replace(galleryDefinition, `"Linux"`, `"Windows"`, 1), "", "generalized Linux"},
		{"purchase plan", `{"properties":{"osType":"Linux","osState":"Generalized","purchasePlan":{"name":"plan","product":"product","publisher":"publisher"}}}`, "", "purchase plan"},
		{"oversized OS", galleryDefinition, strings.Replace(galleryVersion, `"sizeInGB":32`, `"sizeInGB":128`, 1), "at least image size 128"},
		{"missing OS", galleryDefinition, `{"properties":{"storageProfile":{}}}`, "OS metadata is missing"},
		{"embedded data disks", galleryDefinition, `{"properties":{"storageProfile":{"osDiskImage":{"sizeInGB":32},"dataDiskImages":[{"lun":0}]}}}`, "containing data disks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig()
			c.VM.ImageID = "/subscriptions/" + testSubscription + "/resourceGroups/rg-images/providers/Microsoft.Compute/galleries/workers/images/linux/versions/1.2.3"
			steps := []restStep{{method: "GET", path: "/galleries/workers/images/linux", code: 200, body: tc.definition}}
			if tc.version != "" {
				steps = append(steps, restStep{method: "GET", path: "/versions/1.2.3", code: 200, body: tc.version})
			}
			service, _ := mockedService(t, steps)
			err := service.checkImage(context.Background(), c)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestValidateImageOSRejectsMissingMetadata(t *testing.T) {
	linux, generalized := to.Ptr(armcompute.OperatingSystemTypesLinux), to.Ptr(armcompute.OperatingSystemStateTypesGeneralized)
	if err := validateImageOS(nil, generalized, nil, 64); err == nil {
		t.Fatal("nil OS must fail")
	}
	if err := validateImageOS(linux, nil, nil, 64); err == nil {
		t.Fatal("nil OS state must fail")
	}
	if err := validateImageOS(linux, generalized, to.Ptr(int32(64)), 64); err != nil {
		t.Fatal(err)
	}
}

const debianImagePath = "/locations/eastus/publishers/debian/artifacttypes/vmimage/offers/debian-13/skus/13-gen2/versions"
const debianVersion = "13.0.20261201"
const debianImageMetadata = `{"location":"eastus","name":"13.0.20261201","properties":{"osDiskImage":{"operatingSystem":"Linux"},"hyperVGeneration":"V2"}}`

func platformConfig(version string) config.Config {
	c := testConfig()
	c.VM.ImageID = ""
	c.VM.ImageReference = &config.ImageReference{Publisher: "debian", Offer: "debian-13", SKU: "13-gen2", Version: version}
	return c
}

func TestPlatformImageCreate(t *testing.T) {
	for _, version := range []string{"latest", debianVersion} {
		t.Run(version, func(t *testing.T) {
			c := platformConfig(version)
			steps := append([]restStep{}, createSteps()[0])
			if version == "latest" {
				steps = append(steps, restStep{method: "GET", path: debianImagePath, respond: func(r *http.Request) (*http.Response, error) {
					if r.URL.Path[len(r.URL.Path)-len(debianImagePath):] != debianImagePath || r.URL.Query().Get("$top") != "1" || r.URL.Query().Get("$orderby") != "name desc" {
						t.Fatalf("wrong latest query: %s", r.URL)
					}
					return jsonResponse(r, 200, `[{"name":"13.0.20261201","location":"eastus"}]`), nil
				}})
			}
			steps = append(steps, restStep{method: "GET", path: debianImagePath + "/" + debianVersion, code: 200, body: debianImageMetadata})
			steps = append(steps, createSteps()[2:]...)
			service, records := mockedService(t, steps)
			if _, err := service.Create(context.Background(), c, testMaterial(t)); err != nil {
				t.Fatal(err)
			}
			var vm armcompute.VirtualMachine
			if err := json.Unmarshal((*records)[len(*records)-1].body, &vm); err != nil {
				t.Fatal(err)
			}
			ref := vm.Properties.StorageProfile.ImageReference
			if ref.ID != nil || stringValue(ref.Publisher) != "debian" || stringValue(ref.Offer) != "debian-13" || stringValue(ref.SKU) != "13-gen2" || stringValue(ref.Version) != debianVersion {
				t.Fatalf("wrong ARM reference: %+v", ref)
			}
			if c.VM.ImageReference.Version != version {
				t.Fatal("caller config mutated")
			}
			assertNoDelete(t, *records)
		})
	}
}

func TestPlatformImagePreflightRejectsUnsupportedMetadata(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"Windows", strings.Replace(debianImageMetadata, `"Linux"`, `"Windows"`, 1), "only Linux"},
		{"missing metadata", `{"location":"eastus","name":"13.0.20261201","properties":{}}`, "OS metadata"},
		{"purchase plan", strings.Replace(debianImageMetadata, `"hyperVGeneration":"V2"`, `"plan":{"name":"paid","publisher":"vendor","product":"paid"}`, 1), "purchase plan"},
		{"embedded data disks", strings.Replace(debianImageMetadata, `"hyperVGeneration":"V2"`, `"dataDiskImages":[{"lun":0}]`, 1), "containing data disks"},
		{"wrong version", strings.Replace(debianImageMetadata, debianVersion, "13.0.20261202", 1), "region/version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := []restStep{createSteps()[0], {method: "GET", path: debianImagePath + "/" + debianVersion, code: 200, body: tc.body}}
			svc, records := mockedService(t, steps)
			_, err := svc.Create(context.Background(), platformConfig(debianVersion), testMaterial(t))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q got %v", tc.want, err)
			}
			for _, r := range *records {
				if r.method != "GET" {
					t.Fatal("invalid platform image caused mutation")
				}
			}
		})
	}
}

func TestPlatformImagePlanAndCreationDigest(t *testing.T) {
	c := platformConfig("latest")
	m := testMaterial(t)
	p := BuildPlan(c)
	if p.ImageID != "" || p.ImageReference == nil || p.ImageReference.Version != "latest" {
		t.Fatal("missing platform reference in plan")
	}
	first, err := ConfigSpecDigest(c, m)
	if err != nil {
		t.Fatal(err)
	}
	c.VM.ImageReference.Version = debianVersion
	second, err := ConfigSpecDigest(c, m)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("image version was not bound to creation digest")
	}
}

func TestPlatformImageWithEphemeralDisk(t *testing.T) {
	c := platformConfig(debianVersion)
	c.VM.OSDisk.Ephemeral = true
	c.VM.OSDisk.SKU = ""
	c.VM.OSDisk.Placement = "ResourceDisk"
	sku := map[string]any{"name": c.VM.Size, "resourceType": "virtualMachines", "locations": []string{c.Azure.Location}, "capabilities": []map[string]string{{"name": "EphemeralOSDiskSupported", "value": "True"}, {"name": "MaxResourceVolumeMB", "value": "65536"}}}
	steps := []restStep{createSteps()[0], {method: "GET", path: debianImagePath + "/" + debianVersion, code: 200, body: debianImageMetadata}, {method: "GET", path: "/skus", code: 200, body: jsonBody(map[string]any{"value": []any{sku}})}}
	steps = append(steps, createSteps()[2:]...)
	svc, records := mockedService(t, steps)
	if _, err := svc.Create(context.Background(), c, testMaterial(t)); err != nil {
		t.Fatal(err)
	}
	var vm armcompute.VirtualMachine
	if err := json.Unmarshal((*records)[len(*records)-1].body, &vm); err != nil {
		t.Fatal(err)
	}
	profile := vm.Properties.StorageProfile
	if profile.ImageReference.ID != nil || stringValue(profile.ImageReference.Version) != debianVersion || profile.OSDisk.DiffDiskSettings == nil || *profile.OSDisk.DiffDiskSettings.Option != armcompute.DiffDiskOptionsLocal || profile.OSDisk.ManagedDisk != nil {
		t.Fatal("wrong image or ephemeral disk payload")
	}
}

func TestPlatformImageLatestNotAvailableFailsBeforeWrite(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
	}{{200, `[]`}, {403, `{"error":{"code":"AuthorizationFailed","message":"denied"}}`}, {200, `[{"name":"latest"}]`}} {
		svc, records := mockedService(t, []restStep{createSteps()[0], {method: "GET", path: debianImagePath, code: tc.code, body: tc.body}})
		if _, err := svc.Create(context.Background(), platformConfig("latest"), testMaterial(t)); err == nil {
			t.Fatal("invalid latest accepted")
		}
		if len(*records) != 2 || (*records)[1].method != "GET" {
			t.Fatal("latest failure should not mutate")
		}
	}
}
