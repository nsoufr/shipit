package tracking

import (
	"errors"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
)

var ErrReservationCapacity = errors.New("execution reservation capacity reached")

type ClaimID string

type Reservation struct {
	ID           ClaimID    `json:"id"`
	ProjectID    project.ID `json:"project_id"`
	TaskID       TaskID     `json:"task_id"`
	TaskRevision uint64     `json:"task_revision"`
	Revision     uint64     `json:"revision"`
	ReservedAt   time.Time  `json:"reserved_at"`
	ReleasedAt   time.Time  `json:"released_at,omitzero"`
	ReleasedBy   string     `json:"released_by,omitempty"`
}

type Reservations struct{}

func (l *Local) Reservations(config.Config) *Reservations {
	return &Reservations{}
}

func (r *Reservations) Reserve(project.ID, TaskID, uint64) (Reservation, error) {
	return Reservation{}, ErrInvalid
}

func (r *Reservations) Release(project.ID, ClaimID, uint64, string) (Reservation, error) {
	return Reservation{}, ErrInvalid
}

func (r *Reservations) ActiveForTask(project.ID, TaskID) (Reservation, error) {
	return Reservation{}, ErrInvalid
}

func (r *Reservations) List(project.ID, PageRequest) (Page[Reservation], error) {
	return Page[Reservation]{}, ErrInvalid
}
