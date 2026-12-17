package commit

import "github.com/Motmedel/github_osint/pkg/github/types/repository"

type Author struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	// Date is when the commit was authored or committed, in RFC 3339.
	Date string `json:"date"`
}

type CommitData struct {
	Author    *Author `json:"author"`
	Committer *Author `json:"committer"`
}

type Commit struct {
	Commit *CommitData `json:"commit"`
}

// Account is the GitHub account a commit's author address is registered on.
type Account struct {
	Login string `json:"login"`
}

// SearchItem is a commit as the commit search returns it, which names the repository it is in.
type SearchItem struct {
	Sha    string      `json:"sha"`
	Commit *CommitData `json:"commit"`
	// Author is nil when the author's address is registered on no account.
	Author     *Account               `json:"author"`
	Repository *repository.Repository `json:"repository"`
}

type SearchPage struct {
	TotalCount        int           `json:"total_count"`
	IncompleteResults bool          `json:"incomplete_results"`
	Items             []*SearchItem `json:"items"`
}

// SearchResult is what a search found, over all the pages GitHub serves of it.
type SearchResult struct {
	// TotalCount is how many commits match, which is more than len(Items) when not all of them
	// were fetched.
	TotalCount int
	// Incomplete is whether GitHub's search timed out on some page, leaving matches out.
	Incomplete bool
	// Limited is whether the search stopped at the limit it was given.
	Limited bool
	// Skipped is whether commits may have been passed over: more of them share one second than
	// GitHub serves of a search, or one's date could not be read.
	Skipped bool
	Items   []*SearchItem
}
