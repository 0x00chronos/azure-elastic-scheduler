package azurevm

import (
	"context"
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
