package model

// LatestVersion makes a product entry follow the newest version of a release.
const LatestVersion = "@latest"

// ProductRelease is one release inside a product. Version is either a specific
// version, which stays pinned, or LatestVersion.
type ProductRelease struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Product is a user-owned collection of releases that can span organizations.
// It is stored in the "product" collection.
type Product struct {
	Key         string           `json:"_key,omitempty"`
	UserID      string           `json:"userid"` // _key of the owning user
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Releases    []ProductRelease `json:"releases"`
	CreatedAt   string           `json:"created_at"`
	UpdatedAt   string           `json:"updated_at"`
}
