package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Where picks rows by their columns. A nil value means null, and a slice means
// any of its values.
type Where map[string]any

// Fields are the columns to change, and their new values.
type Fields map[string]any

// Add inserts a row. An id that the database gives is set on it.
func Add[T any](tx *Tx, row *T) error {
	return check(tx.g.Create(row).Error)
}

// AddAll inserts rows, in order.
func AddAll[T any](tx *Tx, rows []T) error {
	if len(rows) == 0 {
		return nil
	}
	return check(tx.g.Create(&rows).Error)
}

// Get reads a row by its id.
func Get[T any](tx *Tx, id int64) (*T, error) {
	return First[T](tx, Where{"id": id})
}

// First reads the first row that matches, in the order given, or by id.
func First[T any](tx *Tx, where Where, order ...string) (*T, error) {
	var row T
	q := tx.g.Model(&row).Where(map[string]any(where))
	for _, o := range order {
		q = q.Order(o)
	}
	err := q.Limit(1).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &row, err
}

// Find lists the rows of one table that match, in the order given.
func Find[T any](tx *Tx, where Where, order ...string) ([]T, error) {
	var rows []T
	q := tx.g.Model(new(T)).Where(map[string]any(where))
	for _, o := range order {
		q = q.Order(o)
	}
	err := q.Find(&rows).Error
	return rows, err
}

// Count counts the rows that match.
func Count[T any](tx *Tx, where Where) (int, error) {
	var n int64
	err := tx.g.Model(new(T)).Where(map[string]any(where)).Count(&n).Error
	return int(n), err
}

// Exists reports whether any row matches.
func Exists[T any](tx *Tx, where Where) (bool, error) {
	n, err := Count[T](tx, where)
	return n > 0, err
}

// Set changes fields of the row with this id. It is an error if there is none.
func Set[T any](tx *Tx, id int64, fields Fields) error {
	n, err := SetWhere[T](tx, Where{"id": id}, fields)
	if err == nil && n == 0 {
		err = ErrNotFound
	}
	return err
}

// SetWhere changes fields of every row that matches, and says how many it changed.
func SetWhere[T any](tx *Tx, where Where, fields Fields) (int, error) {
	if len(where) == 0 {
		return 0, errors.New("store: an update needs a condition")
	}
	for k, v := range fields {
		fields[k] = utc([]any{v})[0]
	}
	r := tx.g.Model(new(T)).Where(map[string]any(where)).Updates(map[string]any(fields))
	return int(r.RowsAffected), check(r.Error)
}

// Delete removes every row that matches, and says how many it removed.
func Delete[T any](tx *Tx, where Where) (int, error) {
	if len(where) == 0 {
		return 0, errors.New("store: a delete needs a condition")
	}
	r := tx.g.Where(map[string]any(where)).Delete(new(T))
	return int(r.RowsAffected), check(r.Error)
}

// IsConflict reports whether err is a row that would break a unique rule.
func IsConflict(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// check gives the database's errors as they are; it is the place to translate them.
func check(err error) error { return err }

// The functions below run SQL written in this package. Parameters are "?".

func (tx *Tx) exec(q string, args ...any) (int, error) {
	r := tx.g.Exec(q, utc(args)...)
	return int(r.RowsAffected), check(r.Error)
}

// one scans the single row of a query into dest. It returns ErrNotFound if there is none.
func (tx *Tx) one(q string, args []any, dest ...any) error {
	rows, err := tx.g.Raw(q, utc(args)...).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return ErrNotFound
	}
	wrapped := make([]any, len(dest))
	for i, d := range dest {
		wrapped[i] = wrap(reflect.ValueOf(d).Elem())
	}
	if err := rows.Scan(wrapped...); err != nil {
		return err
	}
	return rows.Close()
}

// value is one for a query whose single row always exists, such as a count.
func value[T any](tx *Tx, q string, args ...any) (T, error) {
	var v T
	err := tx.one(q, args, &v)
	return v, err
}

// list scans every row of a query into a T: a struct gets the columns in the
// order of its fields, and anything else gets the one column.
func list[T any](tx *Tx, q string, args ...any) ([]T, error) {
	rows, err := tx.g.Raw(q, utc(args)...).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		var v T
		if err := rows.Scan(targets(reflect.ValueOf(&v).Elem())...); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

var (
	timeType    = reflect.TypeOf(time.Time{})
	rawType     = reflect.TypeOf(json.RawMessage{})
	bytesType   = reflect.TypeOf([]byte(nil))
	scannerType = reflect.TypeOf((*sql.Scanner)(nil)).Elem()
)

// targets gives the places to scan a row into: the fields of a struct, those of
// embedded structs in place, or the value itself.
func targets(v reflect.Value) []any {
	if v.Kind() != reflect.Struct || v.Type() == timeType || reflect.PointerTo(v.Type()).Implements(scannerType) {
		return []any{wrap(v)}
	}
	var out []any
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if !f.IsExported() {
			continue
		}
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			out = append(out, targets(v.Field(i))...)
			continue
		}
		out = append(out, wrap(v.Field(i)))
	}
	return out
}

// wrap returns something to scan one column into v. JSON and times stored as
// text need converting; the rest database/sql converts itself.
func wrap(v reflect.Value) any {
	t := v.Type()
	elem := t
	if t.Kind() == reflect.Pointer {
		elem = t.Elem()
	}
	switch {
	case elem == timeType:
		return converter{v}
	case reflect.PointerTo(t).Implements(scannerType), t == bytesType:
		return v.Addr().Interface()
	case t == rawType, elem.Kind() == reflect.Slice, elem.Kind() == reflect.Map, elem.Kind() == reflect.Struct:
		return converter{v} // JSON
	}
	return v.Addr().Interface()
}

type converter struct{ v reflect.Value }

func (c converter) Scan(src any) error {
	if src == nil {
		c.v.SetZero()
		return nil
	}
	t := c.v.Type()
	if t == timeType || t.Kind() == reflect.Pointer && t.Elem() == timeType {
		tm, err := asTime(src)
		if err != nil {
			return err
		}
		if t == timeType {
			c.v.Set(reflect.ValueOf(tm))
		} else {
			c.v.Set(reflect.ValueOf(&tm))
		}
		return nil
	}
	var b []byte
	switch s := src.(type) {
	case string:
		b = []byte(s)
	case []byte:
		b = append([]byte(nil), s...)
	default:
		return fmt.Errorf("store: cannot read %T as %s", src, t)
	}
	if t == rawType {
		c.v.SetBytes(b)
		return nil
	}
	return json.Unmarshal(b, c.v.Addr().Interface())
}

// TimeFormat is how times are stored: as text in UTC, which then compare as text.
const TimeFormat = "2006-01-02 15:04:05.999999999-07:00"

func asTime(src any) (time.Time, error) {
	switch s := src.(type) {
	case time.Time:
		return s.UTC(), nil
	case string:
		t, err := time.Parse(TimeFormat, s)
		return t.UTC(), err
	}
	return time.Time{}, fmt.Errorf("store: cannot read %T as a time", src)
}

// utc puts times in UTC, so that they compare as text with the stored ones.
func utc(args []any) []any {
	for i, a := range args {
		switch t := a.(type) {
		case time.Time:
			args[i] = t.UTC()
		case *time.Time:
			if t != nil {
				u := t.UTC()
				args[i] = &u
			}
		}
	}
	return args
}

// js turns a value into JSON text for a parameter.
func js(v any) string {
	if r, ok := v.(json.RawMessage); ok {
		if r == nil {
			return "null"
		}
		return string(r)
	}
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// Unchecked runs fn with the database's checks on rows turned off. It is for
// tests that need a row that the rules would refuse.
func Unchecked(tx *Tx, fn func() error) error {
	if _, err := tx.exec("pragma ignore_check_constraints = on"); err != nil {
		return err
	}
	err := fn()
	if _, e := tx.exec("pragma ignore_check_constraints = off"); err == nil {
		err = e
	}
	return err
}
