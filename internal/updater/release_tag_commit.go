package updater

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	gitremoterefs "github.com/kjanat/git-remote-refs/go"
)

const (
	releaseTagLookupResponseByteLimit = 8 << 20
	releaseTagRefNamespace            = "refs/tags/"
)

var (
	errReleaseTagLookupFailed             = errors.New("release tag lookup failed")
	errReleaseTagMissingFromGitRepository = errors.New("release tag is missing from the Git repository")
	errReleaseTagTargetMustBeACommit      = errors.New("release tag must point at a commit")
	errReleaseTagCommitUnresolved         = errors.New("attestation identity needs the commit of the release tag")
)

func githubGitRepositoryCloneURL(owner, repository string) string {
	return "https://github.com/" + owner + "/" + repository + ".git"
}

func resolveReleaseTagCommitThroughGitSmartHTTP(ctx context.Context, httpClient *http.Client, gitRepositoryURL, releaseTag string) (_ string, result error) {
	client, err := gitremoterefs.NewWithOptions(ctx, httpClient, gitremoterefs.ClientOptions{MaxResponseBytes: releaseTagLookupResponseByteLimit})
	if err != nil {
		return "", fmt.Errorf("start the git-remote-refs client: %w", err)
	}
	defer func() { result = errors.Join(result, client.Close(context.WithoutCancel(ctx))) }()
	releaseTagRefName := releaseTagRefNamespace + releaseTag
	releaseTagCommit := ""
	err = client.WithSession(ctx, gitRepositoryURL, func(session *gitremoterefs.Session) error {
		ref, found, err := session.GetRef(releaseTagRefName)
		if err != nil {
			return fmt.Errorf("list %s: %w", releaseTagRefName, err)
		}
		if !found {
			return fmt.Errorf("%w: %s", errReleaseTagMissingFromGitRepository, releaseTagRefName)
		}
		peeled, err := session.Peel(ref.OID)
		if err != nil {
			return fmt.Errorf("peel object %s of %s: %w", ref.OID, releaseTagRefName, err)
		}
		commit, isCommit := peeled.Target.(*gitremoterefs.Commit)
		if !isCommit {
			return fmt.Errorf("%w: %s points at a %s object", errReleaseTagTargetMustBeACommit, releaseTagRefName, peeled.Target.Kind())
		}
		releaseTagCommit = commit.OID

		return nil
	})
	if err != nil {
		return "", describeReleaseTagLookupFailure(gitRepositoryURL, releaseTagRefName, err)
	}

	return releaseTagCommit, nil
}

func describeReleaseTagLookupFailure(gitRepositoryURL, releaseTagRefName string, err error) error {
	var gitFailure *gitremoterefs.Error
	if errors.As(err, &gitFailure) && gitFailure.Status != 0 {
		return fmt.Errorf("%w: %s answered HTTP %d %s to the lookup of %s: %w", errReleaseTagLookupFailed, gitRepositoryURL, gitFailure.Status, http.StatusText(gitFailure.Status), releaseTagRefName, err)
	}

	return fmt.Errorf("%w: %s in %s: %w", errReleaseTagLookupFailed, releaseTagRefName, gitRepositoryURL, err)
}
