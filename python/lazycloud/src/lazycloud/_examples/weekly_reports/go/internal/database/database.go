// Package database runs the report's SQL files against Postgres.
package database

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"weekly-reports/internal/report"
)

//go:embed queries/totals.sql
var totalsSQL string

//go:embed queries/top_products.sql
var topProductsSQL string

// Figures reads a week and the one before it in a read-only transaction.
func Figures(ctx context.Context, databaseURL string, week report.Week) (report.Figures, error) {
	figures := report.Figures{Week: week}
	config, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return figures, err
	}
	config.ConnectTimeout = 10 * time.Second
	connection, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return figures, err
	}
	defer connection.Close(ctx)
	tx, err := connection.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return figures, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '30s'"); err != nil {
		return figures, err
	}

	if figures.Totals, err = totals(ctx, tx, week); err != nil {
		return figures, err
	}
	if figures.Previous, err = totals(ctx, tx, week.Previous()); err != nil {
		return figures, err
	}
	rows, _ := tx.Query(ctx, topProductsSQL, bounds(week)) // CollectRows returns its error.
	figures.TopProducts, err = pgx.CollectRows(rows, pgx.RowToStructByName[report.ProductSales])
	if err != nil {
		return figures, fmt.Errorf("run top_products.sql: %w", err)
	}
	return figures, nil
}

func totals(ctx context.Context, tx pgx.Tx, week report.Week) (report.Totals, error) {
	rows, _ := tx.Query(ctx, totalsSQL, bounds(week)) // CollectExactlyOneRow returns its error.
	found, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[report.Totals])
	if err != nil {
		return found, fmt.Errorf("run totals.sql: %w", err)
	}
	return found, nil
}

func bounds(week report.Week) pgx.NamedArgs {
	return pgx.NamedArgs{"start": week.Start, "end": week.End}
}
