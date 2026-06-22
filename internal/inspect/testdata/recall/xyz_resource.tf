# SYNTHETIC FIXTURE — invented resource code only (NO client repo content).
# Reproduces the SPIKE-3 structured-naming recall shape: an ENV-CODE-ROLE-NN
# resource-naming template where the org code ("xyz") never enters candidates
# today because it is not FQDN/IP/namespace-shaped.
# Labeled org token: "xyz".

resource "cloud_resource_group" "rg_a" {
  name = "P-XYZ-RG-REACT-01"
}

resource "cloud_resource_group" "rg_b" {
  name = "P-XYZ-DB-API-02"
}

resource "cloud_resource_group" "rg_c" {
  name = "P-XYZ-NET-CORE-03"
}

resource "cloud_resource_group" "rg_d" {
  name = "P-XYZ-APP-WEB-04"
}
