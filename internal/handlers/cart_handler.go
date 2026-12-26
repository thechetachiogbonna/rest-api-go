package handlers

import (
	"errors"
	"net/http"
	"rest-api-go/internal/repository"
	"rest-api-go/internal/types"
	"rest-api-go/internal/utils"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Cart struct {
	Pool *pgxpool.Pool
}

func cartErrorStatus(err error) int {
	switch {
	case errors.Is(err, repository.ErrInvalidQuantity),
		errors.Is(err, repository.ErrQuantityTooLarge),
		errors.Is(err, repository.ErrInvalidID):
		return http.StatusBadRequest
	case errors.Is(err, repository.ErrProductNotFound),
		errors.Is(err, repository.ErrCartItemNotFound):
		return http.StatusNotFound
	case errors.Is(err, repository.ErrInsufficientStock):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func (c *Cart) GetCurrentUserCartItems(w http.ResponseWriter, r *http.Request) {
	userID, ok := r.Context().Value(utils.UserIDKey).(string)
	if !ok || userID == "" {
		utils.WriteError(w, http.StatusUnauthorized, errors.New("Unauthorized"))
		return
	}

	items, totalCost, err := repository.GetCurrentUserCartItems(c.Pool, userID)
	if err != nil {
		utils.WriteError(w, cartErrorStatus(err), err)
		return
	}

	if err := utils.WriteJson(w, http.StatusOK, map[string]any{
		"items":      items,
		"total_cost": totalCost,
	}); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, err)
	}
}

func (c *Cart) AddItemToCart(w http.ResponseWriter, r *http.Request) {
	userID, ok := r.Context().Value(utils.UserIDKey).(string)
	if !ok || userID == "" {
		utils.WriteError(w, http.StatusUnauthorized, errors.New("Unauthorized"))
		return
	}

	var payload types.AddItemToCartPayload
	if err := utils.ParseJson(r, &payload); err != nil {
		utils.WriteError(w, http.StatusBadRequest, err)
		return
	}

	if err := utils.Validate.Struct(payload); err != nil {
		utils.WriteError(w, http.StatusBadRequest, err)
		return
	}

	err := repository.AddItemToCart(c.Pool, userID, payload.ProductID, payload.Quantity)
	if err != nil {
		utils.WriteError(w, cartErrorStatus(err), err)
		return
	}

	utils.WriteJson(w, http.StatusCreated, map[string]string{"message": "product added to cart successfully."})
}

func (c *Cart) UpdateCartItemQuantity(w http.ResponseWriter, r *http.Request) {
	userID, ok := r.Context().Value(utils.UserIDKey).(string)
	if !ok || userID == "" {
		utils.WriteError(w, http.StatusUnauthorized, errors.New("Unauthorized"))
		return
	}

	itemID := r.PathValue("item_id")

	var payload types.UpdateCartItemQuantityPayload
	if err := utils.ParseJson(r, &payload); err != nil {
		utils.WriteError(w, http.StatusBadRequest, err)
		return
	}

	if err := utils.Validate.Struct(payload); err != nil {
		utils.WriteError(w, http.StatusBadRequest, err)
		return
	}

	err := repository.UpdateCartItemQuantity(c.Pool, userID, itemID, payload.Quantity)
	if err != nil {
		utils.WriteError(w, cartErrorStatus(err), err)
		return
	}

	utils.WriteJson(w, http.StatusOK, map[string]string{"message": "cart item quantity updated successfully."})
}

func (c *Cart) RemoveCartItem(w http.ResponseWriter, r *http.Request) {
	userID, ok := r.Context().Value(utils.UserIDKey).(string)
	if !ok || userID == "" {
		utils.WriteError(w, http.StatusUnauthorized, errors.New("Unauthorized"))
		return
	}

	itemID := r.PathValue("item_id")

	err := repository.RemoveCartItem(c.Pool, userID, itemID)
	if err != nil {
		utils.WriteError(w, cartErrorStatus(err), err)
		return
	}

	utils.WriteJson(w, http.StatusOK, map[string]string{"message": "cart item removed successfully."})
}
