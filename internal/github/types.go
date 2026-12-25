package github

type GithubUser struct {
	Login     string `json:"login"`
	Followers int    `json:"followers"`
	Following int    `json:"following"`
}

type GithubBlockURI struct {
	Path   string
	Method string
}
