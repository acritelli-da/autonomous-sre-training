package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// JSON tags match the catalog service's /products response (cmd/catalog).
type Product struct {
	ID          int    `json:"id"`
	SKU         string `json:"sku"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Category    string `json:"category"`
	Emoji       string `json:"emoji"`
	PriceCents  int    `json:"price_cents"`
	Stock       int    `json:"stock"`
}

type CartLine struct {
	Product  Product
	Quantity int
}

func (l CartLine) SubtotalCents() int { return l.Product.PriceCents * l.Quantity }
func (l CartLine) OverStock() bool    { return l.Quantity > l.Product.Stock }

type Cart struct {
	ID    string
	Lines []CartLine
}

func (c Cart) TotalCents() int {
	t := 0
	for _, l := range c.Lines {
		t += l.SubtotalCents()
	}
	return t
}

func (c Cart) ItemCount() int {
	n := 0
	for _, l := range c.Lines {
		n += l.Quantity
	}
	return n
}

type Order struct {
	ID              int64
	CartID          string
	CustomerName    string
	Email           string
	ShippingAddress string
	TotalCents      int
	Status          string
	CreatedAt       time.Time
	Items           []OrderItem
}

type OrderItem struct {
	ProductName    string
	UnitPriceCents int
	Quantity       int
}

func (i OrderItem) SubtotalCents() int { return i.UnitPriceCents * i.Quantity }

var (
	ErrEmptyCart = errors.New("your cart is empty")
	ErrNotFound  = errors.New("not found")
)

type StockError struct {
	Product   string
	Available int
}

func (e *StockError) Error() string {
	if e.Available == 0 {
		return fmt.Sprintf("Sorry, %s is out of stock.", e.Product)
	}
	return fmt.Sprintf("Sorry, only %d of %s left in stock.", e.Available, e.Product)
}

type Store struct {
	db *pgxpool.Pool
}

const productCols = `id, sku, name, description, category, emoji, price_cents, stock`

func scanProduct(row pgx.Row, p *Product) error {
	return row.Scan(&p.ID, &p.SKU, &p.Name, &p.Description, &p.Category, &p.Emoji, &p.PriceCents, &p.Stock)
}

func (s *Store) ListProducts(ctx context.Context) ([]Product, error) {
	rows, err := s.db.Query(ctx, `SELECT `+productCols+` FROM products ORDER BY category, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Product
	for rows.Next() {
		var p Product
		if err := scanProduct(rows, &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) CreateCart(ctx context.Context) (string, error) {
	var id string
	err := s.db.QueryRow(ctx, `INSERT INTO carts DEFAULT VALUES RETURNING id::text`).Scan(&id)
	return id, err
}

func (s *Store) CartExists(ctx context.Context, id string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM carts WHERE id = $1)`, id).Scan(&ok)
	return ok, err
}

func (s *Store) GetCart(ctx context.Context, id string) (Cart, error) {
	cart := Cart{ID: id}
	rows, err := s.db.Query(ctx, `
		SELECT p.id, p.sku, p.name, p.description, p.category, p.emoji, p.price_cents, p.stock, ci.quantity
		FROM cart_items ci JOIN products p ON p.id = ci.product_id
		WHERE ci.cart_id = $1
		ORDER BY ci.added_at, p.id`, id)
	if err != nil {
		return cart, err
	}
	defer rows.Close()
	for rows.Next() {
		var l CartLine
		p := &l.Product
		if err := rows.Scan(&p.ID, &p.SKU, &p.Name, &p.Description, &p.Category, &p.Emoji, &p.PriceCents, &p.Stock, &l.Quantity); err != nil {
			return cart, err
		}
		cart.Lines = append(cart.Lines, l)
	}
	return cart, rows.Err()
}

// AddToCart increments the quantity of a product in the cart.
func (s *Store) AddToCart(ctx context.Context, cartID string, productID, qty int) (string, error) {
	var name string
	err := s.db.QueryRow(ctx, `
		WITH ins AS (
			INSERT INTO cart_items (cart_id, product_id, quantity)
			SELECT $1, p.id, $3 FROM products p WHERE p.id = $2
			ON CONFLICT (cart_id, product_id)
			DO UPDATE SET quantity = cart_items.quantity + EXCLUDED.quantity
			RETURNING product_id
		), touch AS (
			UPDATE carts SET updated_at = now() WHERE id = $1
		)
		SELECT p.name FROM ins JOIN products p ON p.id = ins.product_id`,
		cartID, productID, qty).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return name, err
}

// SetCartQuantity sets an absolute quantity; zero or less removes the line.
func (s *Store) SetCartQuantity(ctx context.Context, cartID string, productID, qty int) error {
	if qty <= 0 {
		_, err := s.db.Exec(ctx, `DELETE FROM cart_items WHERE cart_id = $1 AND product_id = $2`, cartID, productID)
		return err
	}
	_, err := s.db.Exec(ctx, `UPDATE cart_items SET quantity = $3 WHERE cart_id = $1 AND product_id = $2`, cartID, productID, qty)
	return err
}

type CheckoutInput struct {
	Name, Email, Address string
}

// Checkout atomically converts the cart into an order: it locks the product
// rows, verifies stock, decrements inventory, writes the order and clears
// the cart, all in one transaction.
func (s *Store) Checkout(ctx context.Context, cartID string, in CheckoutInput) (int64, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT p.id, p.name, p.price_cents, p.stock, ci.quantity
		FROM cart_items ci JOIN products p ON p.id = ci.product_id
		WHERE ci.cart_id = $1
		ORDER BY p.id
		FOR UPDATE OF p`, cartID)
	if err != nil {
		return 0, err
	}
	type line struct {
		id, price, stock, qty int
		name                  string
	}
	var lines []line
	total := 0
	for rows.Next() {
		var l line
		if err := rows.Scan(&l.id, &l.name, &l.price, &l.stock, &l.qty); err != nil {
			rows.Close()
			return 0, err
		}
		lines = append(lines, l)
		total += l.price * l.qty
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(lines) == 0 {
		return 0, ErrEmptyCart
	}
	for _, l := range lines {
		if l.qty > l.stock {
			return 0, &StockError{Product: l.name, Available: l.stock}
		}
	}

	var orderID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO orders (cart_id, customer_name, email, shipping_address, total_cents)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		cartID, in.Name, in.Email, in.Address, total).Scan(&orderID)
	if err != nil {
		return 0, err
	}

	batch := &pgx.Batch{}
	for _, l := range lines {
		batch.Queue(`INSERT INTO order_items (order_id, product_id, product_name, unit_price_cents, quantity)
			VALUES ($1, $2, $3, $4, $5)`, orderID, l.id, l.name, l.price, l.qty)
		batch.Queue(`UPDATE products SET stock = stock - $2 WHERE id = $1`, l.id, l.qty)
	}
	batch.Queue(`DELETE FROM cart_items WHERE cart_id = $1`, cartID)
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return 0, err
	}

	return orderID, tx.Commit(ctx)
}

func (s *Store) GetOrder(ctx context.Context, id int64) (Order, error) {
	var o Order
	err := s.db.QueryRow(ctx, `
		SELECT id, COALESCE(cart_id::text, ''), customer_name, email, shipping_address, total_cents, status, created_at
		FROM orders WHERE id = $1`, id).
		Scan(&o.ID, &o.CartID, &o.CustomerName, &o.Email, &o.ShippingAddress, &o.TotalCents, &o.Status, &o.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, ErrNotFound
	}
	if err != nil {
		return o, err
	}
	rows, err := s.db.Query(ctx, `
		SELECT product_name, unit_price_cents, quantity FROM order_items WHERE order_id = $1 ORDER BY id`, id)
	if err != nil {
		return o, err
	}
	defer rows.Close()
	for rows.Next() {
		var it OrderItem
		if err := rows.Scan(&it.ProductName, &it.UnitPriceCents, &it.Quantity); err != nil {
			return o, err
		}
		o.Items = append(o.Items, it)
	}
	return o, rows.Err()
}
