package radav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

type lockResponse struct {
	Discovery struct {
		Locks []struct {
			Timeout string `xml:"timeout"`
			Token   string `xml:"locktoken>href"`
			Owner   string `xml:"owner"`
		} `xml:"activelock"`
	} `xml:"lockdiscovery"`
}

func (session *Session) lock(ctx context.Context, pathRevisions map[string]svn.Revnum, comment string, steal bool, callback ra.LockCallback) error {
	paths := slices.Sorted(maps.Keys(pathRevisions))
	var result error
	for _, name := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := validateRelpath(name); err != nil {
			return err
		}
		lock, err := session.lockPath(ctx, name, pathRevisions[name], comment, steal)
		if callback != nil {
			if callbackErr := callback(name, lock, err); callbackErr != nil {
				return callbackErr
			}
		} else if err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (session *Session) lockPath(ctx context.Context, name string, revision svn.Revnum, comment string, steal bool) (*svn.Lock, error) {
	var body strings.Builder
	body.WriteString(`<?xml version="1.0" encoding="utf-8"?><lockinfo xmlns="DAV:"><lockscope><exclusive/></lockscope><locktype><write/></locktype>`)
	if comment != "" {
		xmlText(&body, "owner", comment)
	}
	body.WriteString(`</lockinfo>`)
	headers := http.Header{"Content-Type": []string{contentXML}, "Timeout": []string{"Infinite"}}
	if revision.IsValid() {
		headers.Set(headerSVNVersionName, strconv.FormatInt(int64(revision), 10))
	}
	if steal {
		headers.Set(headerSVNOptions, "lock-steal")
	}
	response, err := session.transport.request(ctx, "LOCK", appendURLPath(session.url, name), []byte(body.String()), headers)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(response)
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return nil, lockStatusError(response, name)
	}
	return decodeLock(response, name)
}

func decodeLock(response *http.Response, name string) (*svn.Lock, error) {
	body, err := readDAVMetadataBody(response.Body, maxDAVMetadataBytes)
	if err != nil {
		return nil, err
	}
	var parsed lockResponse
	if err := xml.NewDecoder(bytes.NewReader(body)).Decode(&parsed); err != nil {
		return nil, malformed("invalid LOCK response: %v", err)
	}
	if len(parsed.Discovery.Locks) != 1 || strings.TrimSpace(parsed.Discovery.Locks[0].Token) == "" {
		return nil, malformed("LOCK response contains no lock token")
	}
	value := parsed.Discovery.Locks[0]
	lock := &svn.Lock{Path: name, Token: strings.TrimSpace(value.Token), Owner: response.Header.Get(davxml.LockOwner), Comment: value.Owner}
	if created := response.Header.Get(davxml.CreationDate); created != "" {
		date, err := time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return nil, malformed("invalid lock creation date %q", created)
		}
		lock.CreationDate = date
	}
	if timeout := strings.TrimSpace(value.Timeout); timeout != "" && !strings.EqualFold(timeout, "Infinite") {
		rawSeconds, ok := strings.CutPrefix(strings.ToLower(timeout), "second-")
		seconds, parseErr := strconv.ParseUint(rawSeconds, 10, 32)
		if !ok || parseErr != nil {
			return nil, malformed("invalid lock timeout %q", timeout)
		}
		lock.ExpirationDate = time.Now().Add(time.Duration(seconds) * time.Second)
	}
	return lock, nil
}

func (session *Session) unlock(ctx context.Context, pathTokens map[string]string, breakLock bool, callback ra.LockCallback) error {
	paths := slices.Sorted(maps.Keys(pathTokens))
	var result error
	for _, name := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := validateRelpath(name); err != nil {
			return err
		}
		err := session.unlockPath(ctx, name, pathTokens[name], breakLock)
		if callback != nil {
			if callbackErr := callback(name, nil, err); callbackErr != nil {
				return callbackErr
			}
		} else if err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (session *Session) unlockPath(ctx context.Context, name, token string, breakLock bool) error {
	if breakLock && token == "" {
		lock, err := session.GetLock(ctx, name)
		if err != nil {
			return err
		}
		if lock == nil {
			return svn.NewError(svn.ErrRANotLocked, name)
		}
		token = lock.Token
	}
	if token == "" {
		return svn.NewError(svn.ErrRANotLocked, "empty lock token for "+name)
	}
	trimmed := strings.Trim(token, "<>")
	if err := validateLockToken(trimmed); err != nil {
		return err
	}
	headers := http.Header{"Lock-Token": []string{"<" + trimmed + ">"}}
	if breakLock {
		headers.Set(headerSVNOptions, "lock-break")
	}
	response, err := session.transport.request(ctx, "UNLOCK", appendURLPath(session.url, name), nil, headers)
	if err != nil {
		return err
	}
	defer drainAndClose(response)
	if response.StatusCode != http.StatusNoContent && response.StatusCode != http.StatusOK {
		return lockStatusError(response, name)
	}
	return nil
}

// svnErrorCategorySize matches SVN_ERR_CATEGORY_SIZE in svn_error_codes.h.
const svnErrorCategorySize = 5000

// lockStatusError follows run_locks in libsvn_ra_serf/lock.c.
func lockStatusError(response *http.Response, name string) error {
	if response == nil {
		return statusError(nil)
	}
	server := serverError(response)
	if name == "" && response.Request != nil && response.Request.URL != nil { // The session is at the locked file itself.
		name = path.Base(response.Request.URL.Path)
	}
	status := fmt.Sprintf("(%d %s)", response.StatusCode, statusReason(response))
	var err *svn.Error
	switch response.StatusCode {
	case http.StatusBadRequest:
		err = &svn.Error{Code: svn.ErrFSNoSuchLock, Message: fmt.Sprintf("No lock on path '%s' %s", name, status)}
	case http.StatusForbidden:
		err = &svn.Error{Code: svn.ErrFSLockOwnerMismatch, Message: fmt.Sprintf("Not authorized to perform lock operation on '%s'", name)}
	case http.StatusMethodNotAllowed:
		err = &svn.Error{Code: svn.ErrFSOutOfDate, Message: fmt.Sprintf("Path '%s' doesn't exist in HEAD revision %s", name, status)}
	case http.StatusLocked:
		if server != nil && server.Code/svnErrorCategorySize == svn.ErrFSGeneral/svnErrorCategorySize {
			return server
		}
		err = &svn.Error{Code: svn.ErrFSPathAlreadyLocked, Message: fmt.Sprintf("Path '%s' already locked %s", name, status)}
	default:
		if server != nil {
			return server
		}
		return statusError(response)
	}
	if server == nil {
		return err
	}
	if server.Code == err.Code {
		return server
	}
	err.Child = server
	return err
}

func (session *Session) changeRevProp(ctx context.Context, revision svn.Revnum, name string, value, oldValue []byte, dontCare bool) error {
	if !revision.IsValid() || name == "" {
		return svn.NewError(svn.ErrIncorrectParams, "invalid revision property change")
	}
	atomic := session.info.Capabilities[ra.CapabilityAtomicRevprops]
	if !dontCare && !atomic {
		return svn.NewError(svn.ErrRANotImplemented, "server does not support atomic revision property changes")
	}
	if value == nil && dontCare && atomic {
		current, found, err := session.RevProp(ctx, revision, name)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		oldValue, dontCare = current, false
	}
	body, err := revisionPropertyUpdateXML(name, value, oldValue, dontCare)
	if err != nil {
		return err
	}
	resource, err := session.revisionPropURL(ctx, revision)
	if err != nil {
		return err
	}
	response, err := session.transport.request(ctx, "PROPPATCH", resource, body, http.Header{"Content-Type": []string{contentXML}})
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusPreconditionFailed {
		defer drainAndClose(response)
		_ = responseError(response)
		return svn.NewError(svn.ErrFSPropBasevalueMismatch, "revision property "+name)
	}
	return checkProppatchResponse(response)
}

func revisionPropertyUpdateXML(name string, value, oldValue []byte, dontCare bool) ([]byte, error) {
	properties := svn.Props{name: bytes.Clone(value)}
	var oldValues map[string]*[]byte
	if !dontCare {
		oldValues = map[string]*[]byte{name: nil}
		if oldValue != nil {
			// Use bytes.Clone so a present 0-byte oldValue ([]byte{}) stays non-nil
			// and encodes <S:old-value/> rather than V:absent="true".
			previous := bytes.Clone(oldValue)
			oldValues[name] = &previous
		}
	}
	return propertyUpdateXML(properties, oldValues)
}
