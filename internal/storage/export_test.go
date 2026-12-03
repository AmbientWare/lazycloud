package storage

import "time"

func SetOrphanAge(s *Storage, age time.Duration) { s.orphanAge = age }
