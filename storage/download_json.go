package storage

import "encoding/json"

type downloadOptionsFields DownloadOptions

type downloadOptionsJSON struct {
	downloadOptionsFields
	AuthorizationRequired bool `json:",omitempty"`
}

// MarshalJSON saves download options without the runtime authorizer.
func (o DownloadOptions) MarshalJSON() ([]byte, error) {
	return json.Marshal(downloadOptionsJSON{
		downloadOptionsFields: downloadOptionsFields(o),
		AuthorizationRequired: o.authorizationRequired || o.Authorization != nil,
	})
}

// UnmarshalJSON restores download options and clears any previous authorizer.
func (o *DownloadOptions) UnmarshalJSON(data []byte) error {
	var saved downloadOptionsJSON
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	*o = DownloadOptions(saved.downloadOptionsFields)
	o.authorizationRequired = saved.AuthorizationRequired
	return nil
}
