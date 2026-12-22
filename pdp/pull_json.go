package pdp

import "encoding/json"

type pullRequestFields PullRequest

type pullRequestJSON struct {
	pullRequestFields
	AuthorizationRequired bool `json:",omitempty"`
}

// MarshalJSON saves the pull parameters without the runtime authorizer.
func (r PullRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(pullRequestJSON{
		pullRequestFields:     pullRequestFields(r),
		AuthorizationRequired: r.authorizationRequired || r.Authorization != nil,
	})
}

// UnmarshalJSON restores the pull parameters and clears any previous authorizer.
func (r *PullRequest) UnmarshalJSON(data []byte) error {
	var saved pullRequestJSON
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	*r = PullRequest(saved.pullRequestFields)
	r.authorizationRequired = saved.AuthorizationRequired
	return nil
}
