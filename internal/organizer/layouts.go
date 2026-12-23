package organizer

import (
	"context"
	"errors"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/catalog"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// The layouts endpoints' answers (docs/api-design.md 6.5).
var (
	errLayoutNotFound   = apperr.NotFound("layout_not_found", "No layout of your organization has that ID.")
	errLayoutNameTaken  = apperr.Conflict("layout_name_taken", "Your organization already has a layout with that name at this venue.")
	errLayoutHasTickets = apperr.Conflict("layout_has_tickets",
		"An event using this layout has tickets, so its seats can't be replaced any more.")
	errLayoutPublished = apperr.Conflict("layout_published",
		"A published event uses this layout, so its seats can't be replaced any more.")
	errLayoutInUse = apperr.Conflict("layout_in_use", "An event uses this layout, so it can't be deleted.")
)

// LayoutSummary is one of the organization's layouts in a venue's list.
type LayoutSummary struct {
	ID           int64     `json:"layout_id"`
	Name         string    `json:"name"`
	ImagePath    string    `json:"image_path"`
	SectionCount int64     `json:"section_count"`
	SeatCount    int64     `json:"seat_count"`
	InUse        bool      `json:"in_use"`   // an event uses it
	Editable     bool      `json:"editable"` // no event using it has a ticket or is published (D6)
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// LayoutInput is a new layout: its name, image and sections.
type LayoutInput struct {
	Name      string
	ImagePath string
	Sections  []SectionInput
}

// LayoutPatch is a change to a layout's own fields; nil stays as it is.
type LayoutPatch struct {
	Name      *string
	ImagePath *string
}

// LayoutReader reads a whole layout with its seats, straight from Postgres,
// whether or not fans may see it (catalog.Repository, wired in main): the
// public layout's queries, which always load the seats here (6.5,
// decision 5).
type LayoutReader interface {
	LayoutForOrganizer(ctx context.Context, layoutID int64) (catalog.Layout, error)
}

// LayoutCache deletes a layout's cached entries after a change commits
// (catalog.LayoutForgetter, wired in main); nil without Redis.
type LayoutCache interface {
	ForgetLayout(ctx context.Context, layoutID int64, sectionIDs []int64) error
}

// Layouts is the layouts' rules (V3, D6, D7): an organization's own,
// created with their seats, renamed at any time, their seats replaced
// while no event using them has a ticket or is published, deleted while no
// event uses them.
type Layouts struct {
	repo     *Repository
	reader   LayoutReader
	cache    LayoutCache
	failures *logging.Throttled
	hooks    layoutHooks // unset in production
}

// layoutHooks are points where a test makes another session act at an
// exact moment (export_test.go).
type layoutHooks struct {
	// afterTicketCheck runs inside ReplaceSections' transaction once the
	// layout is locked and found without tickets or a published event,
	// before its seats go.
	afterTicketCheck func()
	// afterUpdateRead runs inside Update's transaction once the layout is
	// locked and read, before the merged fields are written.
	afterUpdateRead func()
	// afterInUseCheck runs inside Delete's transaction once the layout is
	// locked and found unused, before it goes.
	afterInUseCheck func()
}

// NewLayouts returns the layouts service. cache may be nil (no Redis).
func NewLayouts(repo *Repository, reader LayoutReader, cache LayoutCache) *Layouts {
	return &Layouts{repo: repo, reader: reader, cache: cache,
		failures: logging.NewThrottled(logging.ThrottleEvery, time.Now)}
}

// ListForVenue returns the organization's layouts at a venue, oldest first.
// An unknown venue → 404 venue_not_found; a venue with none of theirs → an
// empty list.
func (l *Layouts) ListForVenue(ctx context.Context, orgID, venueID int64) ([]LayoutSummary, error) {
	ok, err := l.repo.venueExists(ctx, venueID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errVenueNotFound
	}
	return l.repo.listOrgVenueLayouts(ctx, orgID, venueID)
}

// Get returns one of the organization's layouts with every seat: the
// ownership check, then the public layout query, never the cache.
func (l *Layouts) Get(ctx context.Context, orgID, layoutID int64) (catalog.Layout, error) {
	ok, err := l.repo.orgLayoutExists(ctx, orgID, layoutID)
	if err != nil {
		return catalog.Layout{}, err
	}
	if !ok {
		return catalog.Layout{}, errLayoutNotFound
	}
	layout, err := l.reader.LayoutForOrganizer(ctx, layoutID)
	if apperr.IsKind(err, apperr.KindNotFound) {
		return catalog.Layout{}, errLayoutNotFound // deleted in between
	}
	return layout, err
}

// Create adds a layout of the organization at a venue (any venue: they are
// shared), with its sections and seats in one transaction.
func (l *Layouts) Create(ctx context.Context, orgID, userID, venueID int64, in LayoutInput) (catalog.Layout, error) {
	if err := checkLayoutFields(&in.Name, &in.ImagePath); err != nil {
		return catalog.Layout{}, err
	}
	plan, err := planLayout(in.Sections)
	if err != nil {
		return catalog.Layout{}, err
	}
	var layoutID int64
	err = l.repo.inTx(ctx, func(tx *Repository) error {
		ok, err := tx.venueExists(ctx, venueID)
		if err != nil {
			return err
		}
		if !ok {
			return errVenueNotFound
		}
		id, taken, err := tx.insertLayout(ctx, orgID, userID, venueID, in.Name, in.ImagePath)
		if err != nil {
			return err
		}
		if taken {
			return errLayoutNameTaken
		}
		layoutID = id
		return tx.insertSeats(ctx, id, plan)
	})
	if err != nil {
		return catalog.Layout{}, err
	}
	return l.Get(ctx, orgID, layoutID)
}

// Update changes a layout's name and image, at any time. The row is locked
// (FOR UPDATE) before it is read, so two changes at once (one renaming it,
// one changing its image) are applied one after the other, each merged
// with the other's result: neither is lost.
func (l *Layouts) Update(ctx context.Context, orgID, userID, layoutID int64, p LayoutPatch) (catalog.Layout, error) {
	err := l.repo.inTx(ctx, func(tx *Repository) error {
		if err := tx.lockOrgLayout(ctx, orgID, layoutID); err != nil {
			return err
		}
		cur, err := tx.orgLayout(ctx, orgID, layoutID)
		if errors.Is(err, errNoRow) {
			return errLayoutNotFound
		}
		if err != nil {
			return err
		}
		if l.hooks.afterUpdateRead != nil {
			l.hooks.afterUpdateRead()
		}
		name, image := cur.name, cur.imagePath
		if p.Name != nil {
			name = *p.Name
		}
		if p.ImagePath != nil {
			image = *p.ImagePath
		}
		if err := checkLayoutFields(&name, &image); err != nil {
			return err
		}
		found, taken, err := tx.updateLayout(ctx, orgID, userID, layoutID, name, image)
		switch {
		case err != nil:
			return err
		case taken:
			return errLayoutNameTaken
		case !found:
			return errLayoutNotFound
		}
		return nil
	})
	if err != nil {
		return catalog.Layout{}, err
	}
	l.forget(ctx, layoutID, nil)
	return l.Get(ctx, orgID, layoutID)
}

// ReplaceSections replaces every section and seat of a layout (6.5,
// decision 4) while no event using it has a ticket (409
// layout_has_tickets) or is published (409 layout_published: fans may be
// looking at its seat map). The layout's row is locked FOR UPDATE before
// the checks, so an event's first ticket (whose seat assignment locks it
// too, build step 4) or its publication (which locks it too, build step 5)
// can't slip in between; a ticket that does reach a seat being deleted
// (its foreign key) makes the delete fail, answered as 409
// layout_has_tickets too. The cached layout is deleted after the commit.
func (l *Layouts) ReplaceSections(ctx context.Context, orgID, userID, layoutID int64, sections []SectionInput) (catalog.Layout, error) {
	plan, err := planLayout(sections)
	if err != nil {
		return catalog.Layout{}, err
	}
	var old []int64
	err = l.repo.inTx(ctx, func(tx *Repository) error {
		if err := tx.lockOrgLayout(ctx, orgID, layoutID); err != nil {
			return err
		}
		has, err := tx.layoutHasTickets(ctx, layoutID)
		if err != nil {
			return err
		}
		if has {
			return errLayoutHasTickets
		}
		pub, err := tx.layoutPublished(ctx, layoutID)
		if err != nil {
			return err
		}
		if pub {
			return errLayoutPublished
		}
		if l.hooks.afterTicketCheck != nil {
			l.hooks.afterTicketCheck()
		}
		if old, err = tx.deleteLayoutSections(ctx, layoutID); err != nil {
			return err
		}
		if err := tx.insertSeats(ctx, layoutID, plan); err != nil {
			return err
		}
		return tx.touchLayout(ctx, userID, layoutID)
	})
	if err != nil {
		return catalog.Layout{}, err
	}
	l.forget(ctx, layoutID, old)
	return l.Get(ctx, orgID, layoutID)
}

// Delete deletes a layout no event uses. The layout's row is locked first:
// an event being created on it (its foreign key) either committed before,
// and is seen → 409 layout_in_use, or waits and then fails. A foreign key
// refusal at the delete answers 409 layout_in_use too, never a 500.
func (l *Layouts) Delete(ctx context.Context, orgID, layoutID int64) error {
	var old []int64
	err := l.repo.inTx(ctx, func(tx *Repository) error {
		if err := tx.lockOrgLayout(ctx, orgID, layoutID); err != nil {
			return err
		}
		used, err := tx.layoutInUse(ctx, layoutID)
		if err != nil {
			return err
		}
		if used {
			return errLayoutInUse
		}
		if l.hooks.afterInUseCheck != nil {
			l.hooks.afterInUseCheck()
		}
		old, err = tx.deleteLayout(ctx, layoutID)
		return err
	})
	if err != nil {
		return err
	}
	l.forget(ctx, layoutID, old)
	return nil
}

// forget deletes the layout's cached entries, tried once; a failure is
// logged (throttled) and left to the entries' TTL. Only a layout fans can
// see is ever cached, and such a layout's seats can't change (D6: a
// published event uses it), but its name and image can.
func (l *Layouts) forget(ctx context.Context, layoutID int64, sectionIDs []int64) {
	if l.cache == nil {
		return
	}
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := l.cache.ForgetLayout(clearCtx, layoutID, sectionIDs); err != nil {
		l.failures.Warn(ctx, "clearing a changed layout from the cache failed; it expires on its own",
			"layout_id", layoutID, "error", err)
	}
}

// checkLayoutFields checks a layout's name and image path (trimmed by the
// handler), in the service so no caller can store bad ones.
func checkLayoutFields(name, imagePath *string) error {
	bad := problems{}
	if msg := textProblem(*name, maxLayoutNameLen); msg != "" {
		bad.add("name", msg)
	}
	if msg := textProblem(*imagePath, maxImagePathLen); msg != "" {
		bad.add("image_path", msg)
	}
	if len(bad) > 0 {
		return apperr.InvalidFields(bad)
	}
	return nil
}
