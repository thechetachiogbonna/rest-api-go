package repository

import (
	"context"
	"errors"
	"fmt"
	"math"
	"rest-api-go/internal/types"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrInvalidQuantity   = errors.New("quantity must be greater than zero")
	ErrQuantityTooLarge  = errors.New("quantity exceeds maximum allowed value")
	ErrCartItemNotFound  = errors.New("cart item not found")
	ErrProductNotFound   = errors.New("product not found")
	ErrInsufficientStock = errors.New("insufficient stock")
	ErrInvalidID         = errors.New("invalid id format")
)

func validateQuantity(quantity int) error {
	if quantity <= 0 {
		return ErrInvalidQuantity
	}
	if quantity > math.MaxInt32 {
		return ErrQuantityTooLarge
	}
	return nil
}

func mapCartError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "22P02": // invalid_text_representation (e.g. malformed UUID)
			return ErrInvalidID
		case "22003": // numeric_value_out_of_range (e.g. INT4 overflow)
			return ErrQuantityTooLarge
		}
	}
	return err
}

func GetCurrentUserCartItems(pool *pgxpool.Pool, userID string) ([]types.CartItem, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	query := `
		SELECT ci.id, ci.cart_id, ci.product_id, ci.quantity, ci.created_at, ci.updated_at,
			p.name, p.slug, p.price
		FROM cart_items ci
		JOIN carts c ON ci.cart_id = c.id
		JOIN products p ON ci.product_id = p.id
		WHERE c.user_id = $1
		ORDER BY ci.created_at, ci.id
	`

	rows, err := pool.Query(ctx, query, userID)
	if err != nil {
		return nil, 0, mapCartError(err)
	}
	defer rows.Close()

	items := make([]types.CartItem, 0)
	totalCost := 0
	for rows.Next() {
		var item types.CartItem
		if err := rows.Scan(
			&item.ID,
			&item.CartID,
			&item.ProductID,
			&item.Quantity,
			&item.CreatedAt,
			&item.UpdatedAt,
			&item.Product.Name,
			&item.Product.Slug,
			&item.Product.Price,
		); err != nil {
			return nil, 0, err
		}

		item.Product.ID = item.ProductID
		item.ItemTotal = item.Product.Price * item.Quantity
		totalCost += item.ItemTotal
		items = append(items, item)
	}

	if err := rows.Err(); err != nil {
		return nil, 0, mapCartError(err)
	}

	return items, totalCost, nil
}

func AddItemToCart(pool *pgxpool.Pool, userID, productID string, quantity int) error {
	if err := validateQuantity(quantity); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// Lock product first to enforce consistent lock order (products -> carts -> cart_items)
		// and report exact available stock if insufficient.
		var availableStock int
		err := tx.QueryRow(ctx, `SELECT stock_quantity FROM products WHERE id = $1 FOR UPDATE`, productID).Scan(&availableStock)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrProductNotFound
			}
			return fmt.Errorf("failed to check stock: %w", err)
		}
		if availableStock < quantity {
			return fmt.Errorf("%w: requested %d, available %d", ErrInsufficientStock, quantity, availableStock)
		}

		query := `
			UPDATE products
			SET stock_quantity = stock_quantity - $1, updated_at = NOW()
			WHERE id = $2
		`
		_, err = tx.Exec(ctx, query, quantity, productID)
		if err != nil {
			return fmt.Errorf("failed to update stock: %w", err)
		}

		var cartID string
		for {
			err = tx.QueryRow(ctx, `
				INSERT INTO carts (user_id)
				VALUES ($1)
				ON CONFLICT (user_id) DO NOTHING
				RETURNING id
			`, userID).Scan(&cartID)
			if err == nil {
				break
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("failed to create cart: %w", err)
			}

			// Lock the cart row (products -> carts -> cart_items) so a concurrent
			// RemoveCartItem cannot delete this cart before our insert commits.
			err = tx.QueryRow(ctx, `SELECT id FROM carts WHERE user_id = $1 FOR UPDATE`, userID).Scan(&cartID)
			if err == nil {
				break
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("failed to lock cart: %w", err)
			}
			// Cart was deleted concurrently between INSERT and SELECT; retry.
		}

		query = `
			INSERT INTO cart_items (cart_id, product_id, quantity)
			VALUES ($1, $2, $3)
			ON CONFLICT (cart_id, product_id) DO UPDATE
			SET quantity = cart_items.quantity + EXCLUDED.quantity,
				updated_at = NOW()
		`
		_, err = tx.Exec(ctx, query, cartID, productID, quantity)
		if err != nil {
			return fmt.Errorf("failed to add item to cart: %w", err)
		}

		return nil
	})
	return mapCartError(err)
}

func UpdateCartItemQuantity(pool *pgxpool.Pool, userID, itemID string, quantity int) error {
	if err := validateQuantity(quantity); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var productID string
		query := `
			SELECT ci.product_id
			FROM cart_items ci
			JOIN carts c ON ci.cart_id = c.id
			WHERE ci.id = $1 AND c.user_id = $2
		`
		err := tx.QueryRow(ctx, query, itemID, userID).Scan(&productID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCartItemNotFound
			}
			return fmt.Errorf("failed to get cart item: %w", err)
		}

		var availableStock int
		err = tx.QueryRow(ctx, `SELECT stock_quantity FROM products WHERE id = $1 FOR UPDATE`, productID).Scan(&availableStock)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCartItemNotFound
			}
			return fmt.Errorf("failed to check stock: %w", err)
		}

		var currentQuantity int
		query = `
			SELECT ci.quantity
			FROM cart_items ci
			JOIN carts c ON ci.cart_id = c.id
			WHERE ci.id = $1 AND c.user_id = $2 AND ci.product_id = $3
			FOR UPDATE OF ci
		`
		err = tx.QueryRow(ctx, query, itemID, userID, productID).Scan(&currentQuantity)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCartItemNotFound
			}
			return fmt.Errorf("failed to lock cart item: %w", err)
		}

		delta := quantity - currentQuantity
		if delta == 0 {
			return nil
		}

		if delta > 0 {
			if availableStock < delta {
				return fmt.Errorf("%w: requested %d more, available %d", ErrInsufficientStock, delta, availableStock)
			}
			query = `
				UPDATE products
				SET stock_quantity = stock_quantity - $1, updated_at = NOW()
				WHERE id = $2
			`
			_, err = tx.Exec(ctx, query, delta, productID)
			if err != nil {
				return fmt.Errorf("failed to update stock: %w", err)
			}
		} else {
			query = `
				UPDATE products
				SET stock_quantity = stock_quantity + $1, updated_at = NOW()
				WHERE id = $2
			`
			_, err = tx.Exec(ctx, query, -delta, productID)
			if err != nil {
				return fmt.Errorf("failed to restore stock: %w", err)
			}
		}

		query = `
			UPDATE cart_items
			SET quantity = $2, updated_at = NOW()
			WHERE id = $1
		`
		_, err = tx.Exec(ctx, query, itemID, quantity)
		if err != nil {
			return fmt.Errorf("failed to update cart item quantity: %w", err)
		}

		return nil
	})
	return mapCartError(err)
}

func RemoveCartItem(pool *pgxpool.Pool, userID, itemID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// Snapshot-read product_id and cart_id without locking cart_items so we can
		// keep the global lock order (products -> carts -> cart_items).
		var productID, cartID string
		query := `
			SELECT ci.product_id, ci.cart_id
			FROM cart_items ci
			JOIN carts c ON ci.cart_id = c.id
			WHERE ci.id = $1 AND c.user_id = $2
		`
		err := tx.QueryRow(ctx, query, itemID, userID).Scan(&productID, &cartID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCartItemNotFound
			}
			return fmt.Errorf("failed to get cart item: %w", err)
		}

		err = tx.QueryRow(ctx, `SELECT id FROM products WHERE id = $1 FOR UPDATE`, productID).Scan(&productID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCartItemNotFound
			}
			return fmt.Errorf("failed to lock product: %w", err)
		}

		err = tx.QueryRow(ctx, `SELECT id FROM carts WHERE id = $1 AND user_id = $2 FOR UPDATE`, cartID, userID).Scan(&cartID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCartItemNotFound
			}
			return fmt.Errorf("failed to lock cart: %w", err)
		}

		var quantity int
		query = `
			DELETE FROM cart_items
			WHERE id = $1 AND cart_id = $2 AND product_id = $3
			RETURNING quantity
		`
		err = tx.QueryRow(ctx, query, itemID, cartID, productID).Scan(&quantity)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCartItemNotFound
			}
			return fmt.Errorf("failed to remove cart item: %w", err)
		}

		query = `
			UPDATE products
			SET stock_quantity = stock_quantity + $1, updated_at = NOW()
			WHERE id = $2
		`
		_, err = tx.Exec(ctx, query, quantity, productID)
		if err != nil {
			return fmt.Errorf("failed to restore stock: %w", err)
		}

		var exists int
		err = tx.QueryRow(ctx, `SELECT 1 FROM cart_items WHERE cart_id = $1 LIMIT 1`, cartID).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			if _, err = tx.Exec(ctx, `DELETE FROM carts WHERE id = $1`, cartID); err != nil {
				return fmt.Errorf("failed to delete empty cart: %w", err)
			}
		} else if err != nil {
			return fmt.Errorf("failed to check remaining cart items: %w", err)
		}

		return nil
	})
	return mapCartError(err)
}
